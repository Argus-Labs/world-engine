package world

import (
	"fmt"
	"reflect"
	"runtime/debug"
	"slices"
)

// System registers a system. Its handle fields are its dependencies and its access set; any other
// field is configuration, taken from the supplied value and never changed afterwards.
// Systems run by stage, then module, then manifest order.
func System[S interface{ Run(Tick) }](template S) Part {
	return systemPart[S]{template: template}
}

// Init registers a system that builds the state a run starts from. Init systems run at
// startup, where they see Tick number 0, and again at the start of the tick after a Reset, before
// that tick's systems. An Init system may hold table, singleton, Entities, Push, Res and Log
// handles only: what it does is the run's starting state, and no one is there to receive a signal,
// an event or a posted message from a world that is still being built. Init systems run in the
// same order as systems do.
func Init[S interface{ Run(Tick) }](template S) Part {
	return systemPart[S]{template: template, init: true}
}

type systemPart[S interface{ Run(Tick) }] struct {
	template S
	init     bool
}

func (systemPart[S]) part() {}

func (p systemPart[S]) install(b *worldBuilder, module moduleRef, stage *StageName) error {
	pending := pendingSystem{
		module:   module,
		manifest: len(b.pending),
		init:     p.init,
		bind: func(s *World, name string) (*registeredSystem, error) {
			return bindSystem(s, name, p.template, p.init)
		},
	}

	if stage != nil {
		pending.stage, pending.staged = *stage, true
	}

	b.pending = append(b.pending, pending)

	return nil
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

// fieldBinder is implemented by every handle type.
type fieldBinder interface {
	bindField(b *systemBinder, field reflect.Value) error
}

// systemCtx is what a running system's handles need from the world.
type systemCtx struct {
	world *World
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
	world  *World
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

// bindSystem builds a registeredSystem from a system value: it copies the value, fills in every
// handle field, and records what those fields touch.
func bindSystem[S interface{ Run(Tick) }](s *World, module string, template S, init bool) (*registeredSystem, error) {
	sysType := reflect.TypeFor[S]()
	if sysType.Kind() != reflect.Struct {
		return nil, fmt.Errorf("%w: system %s must be a struct", ErrInvalidSystem, sysType.String())
	}

	name := module + "." + sysType.Name()
	if sysType.Name() == "" {
		name = module + ".<anonymous>"
	}

	ctx := &systemCtx{world: s}
	binder := &systemBinder{world: s, name: name, ctx: ctx, init: init}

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

// unreachableHandles reports whether t contains a handle inside a pointer, array, slice or map
// (either directly or inside a nested struct), where it cannot be bound.
func unreachableHandles(t reflect.Type, binderIface reflect.Type) bool {
	switch t.Kind() { //nolint:exhaustive // Only composite kinds can lead to a handle type.
	case reflect.Array, reflect.Slice, reflect.Pointer, reflect.Map, reflect.Struct:
		return hasUnreachableHandles(t, binderIface, make(map[reflect.Type]uint8), false)
	default:
		return false
	}
}

func hasUnreachableHandles(t, binderIface reflect.Type, seen map[reflect.Type]uint8, inContainer bool) bool {
	if inContainer && t.Implements(binderIface) {
		return true
	}

	bit := uint8(1)
	if inContainer {
		bit = 2
	}

	if seen[t]&bit != 0 {
		return false
	}

	seen[t] |= bit

	switch t.Kind() { //nolint:exhaustive // Only composite kinds can lead to a handle type.
	case reflect.Array, reflect.Slice, reflect.Pointer:
		return hasUnreachableHandles(t.Elem(), binderIface, seen, true)
	case reflect.Map:
		return hasUnreachableHandles(t.Key(), binderIface, seen, true) ||
			hasUnreachableHandles(t.Elem(), binderIface, seen, true)
	case reflect.Struct:
		for f := range t.Fields() {
			if hasUnreachableHandles(f.Type, binderIface, seen, inContainer) {
				return true
			}
		}

		return false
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
func (s *World) runSystem(sys *registeredSystem, tick Tick) error {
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
			panic("world: a panic inside Cmds.Each was recovered by the system")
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
