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
	reads  []*SchemaEntry // components and singletons it reads
	writes []*SchemaEntry // components and singletons it writes
	sends  []*SchemaEntry
	recvs  []*SchemaEntry
	cmds   []*SchemaEntry
	emits  []*SchemaEntry
	pushes []*SchemaEntry
	drains []*SchemaEntry
	posts  []*SchemaEntry
	// resources are the names of the derived resources it holds.
	resources []string
	entities  bool
	reset     bool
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
func (a *accessSet) addPush(e *SchemaEntry)  { a.pushes = addEntry(a.pushes, e) }
func (a *accessSet) addDrain(e *SchemaEntry) { a.drains = addEntry(a.drains, e) }
func (a *accessSet) addPost(e *SchemaEntry)  { a.posts = addEntry(a.posts, e) }

func addName(list []string, name string) []string {
	if slices.Contains(list, name) {
		return list
	}

	return append(list, name)
}

func overlaps(a, b []*SchemaEntry) bool {
	for _, e := range a {
		if slices.Contains(b, e) {
			return true
		}
	}

	return false
}

// conflicts reports whether two systems could not run at the same time: one writes what the other
// reads or writes, one receives a signal the other sends, both send one signal or emit one event
// (a stream's order is schedule order), both touch one queue or one derived resource, both post
// messages (a tick numbers its posts across every outbox), or either spawns and destroys.
func (a *accessSet) conflicts(b *accessSet) bool {
	return a.entities || b.entities || (len(a.posts) > 0 && len(b.posts) > 0) ||
		overlaps(a.writes, b.writes) || overlaps(a.writes, b.reads) || overlaps(b.writes, a.reads) ||
		overlaps(a.sends, b.recvs) || overlaps(b.sends, a.recvs) ||
		overlaps(a.sends, b.sends) || overlaps(a.emits, b.emits) ||
		overlaps(a.pushes, b.pushes) || overlaps(a.pushes, b.drains) || overlaps(b.pushes, a.drains) ||
		slices.ContainsFunc(a.resources, func(name string) bool { return slices.Contains(b.resources, name) })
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
	// outs are the streams a savepoint must be able to cut back: signals sent, events emitted,
	// queue items pushed and messages posted.
	outs  []outBuffer
	marks []int
	// drains are the queues the system drains. A savepoint puts back what a command took.
	drains     []anyQueue
	drainMarks []int
	// resources are the derived resources the system holds, and built says which of them were
	// built when the open savepoint started.
	resources []*resource
	built     []bool
}

type systemBinder struct {
	shard  *Shard
	name   string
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

func (b *systemBinder) addResource(res *resource) {
	if !slices.Contains(b.ctx.resources, res) {
		b.ctx.resources = append(b.ctx.resources, res)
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
	// Pushes and Drains are the queues the system pushes to and drains.
	Pushes []string
	Drains []string
	// Posts are the outboxes the system posts to.
	Posts []string
	// Resources are the derived resources the system holds.
	Resources []string
	// Entities is set when the system can spawn and destroy.
	Entities bool
	// Reset is set when the system can request a reset of the run.
	Reset bool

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
			Pushes:   names(sys.access.pushes),
			Drains:   names(sys.access.drains),
			Posts:    names(sys.access.posts),
			// A copy, like the lists above: the caller may keep and change what it is given.
			Resources: slices.Clone(sys.access.resources),
			Entities:  sys.access.entities,
			Reset:     sys.access.reset,
			Wave:      wave,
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
	binder := &systemBinder{shard: s, name: name, ctx: ctx, init: init}

	// An addressable copy, so reflection can set its handle fields.
	bound := reflect.New(sysType)
	bound.Elem().Set(reflect.ValueOf(template))

	if err := bindStructFields(binder, name, bound.Elem()); err != nil {
		return nil, err
	}

	if init && (len(binder.access.sends)+len(binder.access.recvs)+len(binder.access.emits) > 0 || binder.access.reset) {
		return nil, fmt.Errorf("%w: Init system %s may only hold table, singleton, Entities, Push, Res and Log handles",
			ErrInvalidSystem, name)
	}

	ctx.marks = make([]int, len(ctx.outs))
	ctx.drainMarks = make([]int, len(ctx.drains))
	ctx.built = make([]bool, len(ctx.resources))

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
		case unreachableHandles(sf.Type, binderIface):
			return fmt.Errorf("%w: %s.%s holds handles in a pointer, array, slice or map, where they cannot be bound",
				ErrInvalidSystem, sysName, sf.Name)
		}
	}

	return nil
}

// unreachableHandles reports whether t is a pointer, array, slice or map that leads to a handle.
// Such a handle would stay unbound, and the system would panic on its first use.
func unreachableHandles(t reflect.Type, binderIface reflect.Type) bool {
	switch t.Kind() { //nolint:exhaustive // Only the kinds that contain another type.
	case reflect.Array, reflect.Slice, reflect.Pointer, reflect.Map:
		elem := t.Elem()

		return elem.Implements(binderIface) || unreachableHandles(elem, binderIface) ||
			(elem.Kind() == reflect.Struct && holdsHandles(elem, binderIface))
	default:
		return false
	}
}

// bindHandleField binds one handle field of a system struct.
func bindHandleField(b *systemBinder, sysName string, sf reflect.StructField, fv reflect.Value) error {
	if !sf.IsExported() {
		return fmt.Errorf("%w: %s.%s (%s)", ErrUnexportedField, sysName, sf.Name, sf.Type.String())
	}

	// A pointer to a handle type has the handle's methods, but there is no handle behind it.
	if sf.Type.Kind() == reflect.Pointer {
		return fmt.Errorf("%w: %s.%s is a pointer to a handle; declare the handle itself",
			ErrInvalidSystem, sysName, sf.Name)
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

		for _, q := range sys.ctx.drains {
			q.begin()
		}

		s.tx.track = sys.ctx.hasCmds
		sys.run(tick)

		// Each clears both flags when it returns. If either is set, a command's function panicked
		// and the system recovered the panic itself: the command is half run, with its savepoint
		// open. That must not commit, so the tick aborts here, under the right system's name.
		if s.tx.inEach || s.tx.inSavepoint {
			panic("cardinal: a panic inside Cmds.Each was recovered by the system")
		}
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
