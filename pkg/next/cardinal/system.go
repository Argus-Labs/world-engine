package cardinal

import (
	"fmt"
	"reflect"
	"runtime/debug"
	"slices"
)

// StageName names a stage. Stages give a shard-wide run order that cuts across modules.
type StageName string

// accessSet is what a system's handle fields say it touches.
type accessSet struct {
	reads    []*SchemaEntry // components and singletons it reads
	writes   []*SchemaEntry // components and singletons it writes
	sends    []*SchemaEntry
	recvs    []*SchemaEntry
	cmds     []*SchemaEntry
	emits    []*SchemaEntry
	entities bool
}

func addEntry(list []*SchemaEntry, entry *SchemaEntry) []*SchemaEntry {
	if slices.Contains(list, entry) {
		return list
	}

	return append(list, entry)
}

func (a *accessSet) addRead(e *SchemaEntry)  { a.reads = addEntry(a.reads, e) }
func (a *accessSet) addWrite(e *SchemaEntry) { a.writes = addEntry(a.writes, e) }
func (a *accessSet) addSend(e *SchemaEntry)  { a.sends = addEntry(a.sends, e) }
func (a *accessSet) addRecv(e *SchemaEntry)  { a.recvs = addEntry(a.recvs, e) }
func (a *accessSet) addCmd(e *SchemaEntry)   { a.cmds = addEntry(a.cmds, e) }
func (a *accessSet) addEmit(e *SchemaEntry)  { a.emits = addEntry(a.emits, e) }

func overlaps(a, b []*SchemaEntry) bool {
	for _, e := range a {
		if slices.Contains(b, e) {
			return true
		}
	}

	return false
}

// conflicts reports whether two systems could not run at the same time: one writes what the other
// reads or writes, one receives a signal the other sends, or either spawns and destroys.
func (a *accessSet) conflicts(b *accessSet) bool {
	return a.entities || b.entities ||
		overlaps(a.writes, b.writes) || overlaps(a.writes, b.reads) || overlaps(b.writes, a.reads) ||
		overlaps(a.sends, b.recvs) || overlaps(b.sends, a.recvs)
}

// fieldBinder is implemented by every handle type.
type fieldBinder interface {
	bindField(b *systemBinder, field reflect.Value) error
}

// systemCtx is what a running system's handles need from the shard.
type systemCtx struct {
	shard *Shard
	// hasCmds is set for a system that holds a Cmds handle, the only kind that opens savepoints.
	hasCmds bool
	// writeSingletons are the singletons a savepoint must be able to restore.
	writeSingletons []anySingleton
	// signalOuts are the streams the system sends on, published when it returns.
	signalOuts []anySignal
	// outs are the streams a savepoint must be able to cut back: signals sent and events emitted.
	outs  []outBuffer
	marks []int
}

type systemBinder struct {
	shard  *Shard
	access accessSet
	ctx    *systemCtx
	init   bool
}

func (b *systemBinder) addWriteSingleton(cell anySingleton) {
	if !slices.Contains(b.ctx.writeSingletons, cell) {
		b.ctx.writeSingletons = append(b.ctx.writeSingletons, cell)
	}
}

func (b *systemBinder) addSignalOut(sig anySignal) {
	if !slices.Contains(b.ctx.signalOuts, sig) {
		b.ctx.signalOuts = append(b.ctx.signalOuts, sig)
		b.addOut(sig)
	}
}

func (b *systemBinder) addOut(out outBuffer) {
	if !slices.Contains(b.ctx.outs, out) {
		b.ctx.outs = append(b.ctx.outs, out)
	}
}

type registeredSystem struct {
	name   string
	module string
	stage  StageName
	typ    reflect.Type
	access accessSet
	ctx    *systemCtx
	run    func(Tick)

	// order keys: stage, then module, then position in the manifest
	stageIdx, moduleIdx, manifestIdx int
}

// ScheduledSystem describes one system in a shard's schedule.
type ScheduledSystem struct {
	// Name is "<module>.<TypeName>".
	Name   string
	Module string
	Stage  StageName
	Type   reflect.Type

	// The system's access set, as wire names.
	Reads    []string
	Writes   []string
	Sends    []string
	Recvs    []string
	Commands []string
	Emits    []string
	// Entities is set when the system can spawn and destroy.
	Entities bool

	// Wave groups adjacent systems whose access sets do not conflict. The shard runs systems one
	// after another whatever the wave; this is an analysis of what could run side by side.
	Wave int
}

func names(entries []*SchemaEntry) []string {
	out := make([]string, len(entries))
	for i, e := range entries {
		out[i] = e.Name
	}

	return out
}

func describeSystems(systems []*registeredSystem) []ScheduledSystem {
	out := make([]ScheduledSystem, len(systems))
	wave, waveStart := 0, 0

	for i, sys := range systems {
		for _, earlier := range systems[waveStart:i] {
			if earlier.access.conflicts(&sys.access) {
				wave++
				waveStart = i

				break
			}
		}

		out[i] = ScheduledSystem{
			Name:     sys.name,
			Module:   sys.module,
			Stage:    sys.stage,
			Type:     sys.typ,
			Reads:    names(sys.access.reads),
			Writes:   names(sys.access.writes),
			Sends:    names(sys.access.sends),
			Recvs:    names(sys.access.recvs),
			Commands: names(sys.access.cmds),
			Emits:    names(sys.access.emits),
			Entities: sys.access.entities,
			Wave:     wave,
		}
	}

	return out
}

// bindSystem builds a registeredSystem from a system value: it copies the value, fills in every
// handle field, and records what those fields touch.
func bindSystem[S interface{ Run(Tick) }](s *Shard, module string, template S, init bool) (*registeredSystem, error) {
	sysType := reflect.TypeFor[S]()
	if sysType.Kind() != reflect.Struct {
		return nil, fmt.Errorf("%w: system %s must be a struct", ErrInvalidSystem, sysType.String())
	}

	name := module + "." + sysType.Name()
	if sysType.Name() == "" {
		name = module + ".<anonymous>"
	}

	ctx := &systemCtx{shard: s}
	binder := &systemBinder{shard: s, ctx: ctx, init: init}

	// An addressable copy, so reflection can set its handle fields.
	bound := reflect.New(sysType)
	bound.Elem().Set(reflect.ValueOf(template))

	if err := bindStructFields(binder, name, bound.Elem()); err != nil {
		return nil, err
	}

	if init && (len(binder.access.sends)+len(binder.access.recvs)+len(binder.access.emits) > 0) {
		return nil, fmt.Errorf("%w: Init system %s may only hold table, singleton and Entities handles",
			ErrInvalidSystem, name)
	}

	ctx.marks = make([]int, len(ctx.outs))

	instance, ok := reflect.TypeAssert[S](bound.Elem())
	if !ok {
		return nil, fmt.Errorf("%w: failed to finalize system %s", ErrInvalidSystem, name)
	}

	return &registeredSystem{
		name:   name,
		module: module,
		typ:    sysType,
		access: binder.access,
		ctx:    ctx,
		run:    instance.Run,
	}, nil
}

// bindStructFields binds every handle field of structVal, descending into any struct-typed field
// that holds handles, embedded or named. Fields that hold no handles are the system's own
// configuration and are left as the manifest gave them.
func bindStructFields(b *systemBinder, sysName string, structVal reflect.Value) error {
	binderIface := reflect.TypeFor[fieldBinder]()
	structType := structVal.Type()

	for i := range structType.NumField() {
		sf := structType.Field(i)
		fv := structVal.Field(i)

		switch {
		case sf.Type.Implements(binderIface):
			if err := bindHandleField(b, sysName, sf, fv); err != nil {
				return err
			}
		case sf.Type.Kind() == reflect.Struct && holdsHandles(sf.Type, binderIface):
			// reflect can set the exported fields of an embedded struct of unexported type, but
			// nothing under an unexported named field.
			if !sf.IsExported() && !sf.Anonymous {
				return fmt.Errorf("%w: %s.%s holds handles", ErrUnexportedField, sysName, sf.Name)
			}

			if err := bindStructFields(b, sysName, fv); err != nil {
				return err
			}
		}
	}

	return nil
}

// bindHandleField binds one handle field of a system struct.
func bindHandleField(b *systemBinder, sysName string, sf reflect.StructField, fv reflect.Value) error {
	if !sf.IsExported() {
		return fmt.Errorf("%w: %s.%s (%s)", ErrUnexportedField, sysName, sf.Name, sf.Type.String())
	}

	handle, ok := reflect.TypeAssert[fieldBinder](reflect.Zero(sf.Type))
	if !ok {
		return fmt.Errorf("%w: %s.%s", ErrInvalidSystem, sysName, sf.Name)
	}

	if err := handle.bindField(b, fv); err != nil {
		return fmt.Errorf("system %s field %s: %w", sysName, sf.Name, err)
	}

	return nil
}

// holdsHandles reports whether a struct type has a handle field at any depth.
func holdsHandles(t reflect.Type, binderIface reflect.Type) bool {
	for f := range t.Fields() {
		if f.Type.Implements(binderIface) {
			return true
		}

		if f.Type.Kind() == reflect.Struct && holdsHandles(f.Type, binderIface) {
			return true
		}
	}

	return false
}

// runSystem runs one system and turns a panic into an AbortError.
func (s *Shard) runSystem(sys *registeredSystem, tick Tick) error {
	var abort error

	func() {
		defer func() {
			if r := recover(); r != nil {
				abort = &AbortError{System: sys.name, Panic: r, Stack: debug.Stack()}
			}
		}()

		s.tx.track = sys.ctx.hasCmds
		sys.run(tick)
	}()

	if abort != nil {
		return abort
	}

	for _, sig := range sys.ctx.signalOuts {
		sig.publish()
	}

	if sys.ctx.hasCmds {
		s.endSystem()
	}

	return nil
}

// checkSignals enforces the two rules that make a lost signal a startup error: a system that
// sends a signal must have a receiver scheduled after it, and a system that receives one must
// have a sender scheduled before it unless the host may inject the signal.
func checkSignals(systems []*registeredSystem) error {
	for i, sys := range systems {
		for _, sig := range sys.access.sends {
			if !slices.ContainsFunc(systems[i+1:], func(later *registeredSystem) bool {
				return slices.Contains(later.access.recvs, sig)
			}) {
				return fmt.Errorf("%w: %s sent by %s", ErrSignalNeverRead, sig.Name, sys.name)
			}
		}

		for _, sig := range sys.access.recvs {
			if sig.External {
				continue
			}

			if !slices.ContainsFunc(systems[:i], func(earlier *registeredSystem) bool {
				return slices.Contains(earlier.access.sends, sig)
			}) {
				return fmt.Errorf("%w: %s received by %s", ErrSignalNeverSent, sig.Name, sys.name)
			}
		}
	}

	return nil
}
