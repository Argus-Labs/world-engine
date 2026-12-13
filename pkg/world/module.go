package world

import (
	"fmt"
	"math"
	"reflect"
	"slices"
)

// Part is one entry in a module manifest.
type Part interface {
	part()
	// install adds the part to the world being built. stage is the enclosing Stage, if any.
	install(b *worldBuilder, module moduleRef, stage *StageName) error
}

// ModuleDef is a named bundle of state, messages, and systems.
type ModuleDef struct {
	Name  string
	parts []Part

	// runServer is set on one module by WithServer.
	// Keeping it with the manifest lets each game supply its own server
	// without importing networking code into the simulation.
	runServer func(...ModuleDef)
}

// Module declares a module. Its name prefixes the wire name of every type and system it declares.
func Module(name string, parts ...Part) ModuleDef {
	return ModuleDef{
		Name:  name,
		parts: parts,
	}
}

// WithServer binds a server entry point to a game's module list. Used by
// generated code and custom server adapters. The caller retains its modules.
func WithServer(run func(...ModuleDef), mods ...ModuleDef) []ModuleDef {
	if len(mods) == 0 || run == nil {
		panic("world: WithServer requires a server and at least one module")
	}

	for _, mod := range mods {
		if mod.runServer != nil {
			panic("world: the modules already have a server")
		}
	}

	bound := slices.Clone(mods)
	bound[0].runServer = run

	return bound
}

// moduleRef is a module's name and its position among the world's modules.
type moduleRef struct {
	name  string
	index int
}

// pendingSystem is a system waiting for every type to be registered before it is bound.
type pendingSystem struct {
	module   moduleRef
	manifest int
	stage    StageName
	staged   bool
	init     bool
	bind     func(s *World, module string) (*registeredSystem, error)
}

// worldBuilder collects a world's manifests.
type worldBuilder struct {
	world   *World
	plans   *planBuilder
	pending []pendingSystem
}

// declare validates a state or message type and gives it a wire name.
func declare[T any](b *worldBuilder, module moduleRef, kind Kind, opts []Option) (*SchemaEntry, *typePlan, error) {
	goType := reflect.TypeFor[T]()
	if err := validateRegistered(goType, kind); err != nil {
		return nil, nil, err
	}

	entry := &SchemaEntry{Name: module.name + "." + goType.Name(), Module: module.name, Kind: kind, Type: goType}
	if err := applyOptions[T](entry, opts); err != nil {
		return nil, nil, err
	}

	defaultSenders(entry)

	plan, err := b.plans.plan(goType)
	if err != nil {
		return nil, nil, err
	}

	entry.plan = plan

	s := b.world
	if existing, dup := s.byType[goType]; dup {
		return nil, nil, fmt.Errorf("%w: %s already registered as %s", ErrDuplicateType, goType.String(), existing.Name)
	}

	if existing, dup := s.byName[entry.Name]; dup {
		return nil, nil, fmt.Errorf("%w: wire name %s already claimed by %s",
			ErrDuplicateType, entry.Name, existing.Type.String())
	}

	s.byType[goType] = entry
	s.byName[entry.Name] = entry
	s.schema = append(s.schema, entry)

	return entry, plan, nil
}

type componentPart[T any] struct {
	opts []Option
}

func (componentPart[T]) part() {}

func (p componentPart[T]) install(b *worldBuilder, module moduleRef, _ *StageName) error {
	entry, plan, err := declare[T](b, module, KindComponent, p.opts)
	if err != nil {
		return err
	}

	s := b.world
	if len(s.tables) >= math.MaxUint16 {
		return fmt.Errorf("%w: too many component tables", ErrInvalidType)
	}

	tbl := newTable[T](entry, len(s.tables), plan, s.tx, s.ents)
	s.tables = append(s.tables, tbl)
	s.tablesByType[entry.Type] = tbl
	s.ents.tables = s.tables

	return nil
}

// Component declares a table keyed by Entity. Rows die with their entity.
// It takes a Visibility and SyncEvery.
func Component[T any](opts ...Option) Part {
	return componentPart[T]{opts: opts}
}

type singletonPart[T any] struct {
	opts []Option
}

func (singletonPart[T]) part() {}

func (p singletonPart[T]) install(b *worldBuilder, module moduleRef, _ *StageName) error {
	entry, plan, err := declare[T](b, module, KindSingleton, p.opts)
	if err != nil {
		return err
	}

	cell := newSingleton[T](entry, plan)
	b.world.singletons = append(b.world.singletons, cell)
	b.world.singletonsByType[entry.Type] = cell

	return nil
}

// Singleton declares a single value, zero when the world starts. It takes a Visibility and
// PerWorld; by default a reset of the run zeroes it.
func Singleton[T any](opts ...Option) Part {
	return singletonPart[T]{opts: opts}
}

type signalPart[T any] struct {
	opts []Option
}

func (signalPart[T]) part() {}

func (p signalPart[T]) install(b *worldBuilder, module moduleRef, _ *StageName) error {
	entry, _, err := declare[T](b, module, KindSignal, p.opts)
	if err != nil {
		return err
	}

	sig := &signal[T]{entry: entry}
	b.world.signals = append(b.world.signals, sig)
	b.world.signalsByType[entry.Type] = sig

	if entry.External {
		b.world.inputs[entry.Type] = sig
		b.world.inputs[reflect.PointerTo(entry.Type)] = sig
	}

	return nil
}

// Signal declares an intra-tick stream from systems to the systems scheduled after them. Signals
// are never persisted and do not cross ticks. It takes External and, with it, From.
func Signal[T any](opts ...Option) Part {
	return signalPart[T]{opts: opts}
}

type queuePart[T any] struct {
	opts []Option
}

func (queuePart[T]) part() {}

func (p queuePart[T]) install(b *worldBuilder, module moduleRef, _ *StageName) error {
	entry, plan, err := declare[T](b, module, KindQueue, p.opts)
	if err != nil {
		return err
	}

	q := newQueue[T](entry, plan)
	b.world.queues = append(b.world.queues, q)
	b.world.queuesByType[entry.Type] = q

	return nil
}

// Queue declares a persisted first-in, first-out queue of T. Any system may hold Push[T] for it;
// exactly one system must hold Drain[T]. What is queued is state: it is in snapshots and the
// digest, and survives from tick to tick until the draining system takes it. It takes PerWorld;
// by default a reset of the run empties the queue.
func Queue[T any](opts ...Option) Part {
	return queuePart[T]{opts: opts}
}

type outboxPart[T any] struct {
	opts []Option
}

func (outboxPart[T]) part() {}

func (p outboxPart[T]) install(b *worldBuilder, module moduleRef, _ *StageName) error {
	entry, plan, err := declare[T](b, module, KindOutbox, p.opts)
	if err != nil {
		return err
	}

	// An outbox belongs to the world whether or not the manifest says PerWorld: see Outbox.
	entry.PerWorld = true

	box := newOutbox[T](entry, plan)
	b.world.outboxes = append(b.world.outboxes, box)
	b.world.outboxesByType[entry.Type] = box

	return nil
}

// Outbox declares a persisted message to other shards. Any system may hold Post[T] for it. A
// posted message is state from the commit of the tick that posted it until the host acknowledges
// it with an [OutboxAck]: it is in snapshots and the digest, and a [ChangeSet] lists it for the
// host, which publishes it once the tick is durable.
//
// What the outboxes may hold for one destination is bounded by Options.Outbox, when it sets
// limits: see [OutboxLimits].
//
// Nothing but an acknowledgement removes a message. In particular a reset of the run does not:
// an outbox always belongs to the world, and takes PerWorld only to say so. A message is owed to
// another shard, not to the run that posted it. If a reset dropped it, a host that crashed after
// the reset was snapshotted and before the message was published would recover a world that no
// longer knew the message existed.
func Outbox[T any](opts ...Option) Part {
	return outboxPart[T]{opts: opts}
}

type commandPart[T any] struct {
	opts []Option
}

func (commandPart[T]) part() {}

func (p commandPart[T]) install(b *worldBuilder, module moduleRef, _ *StageName) error {
	entry, _, err := declare[T](b, module, KindCommand, p.opts)
	if err != nil {
		return err
	}

	q := &cmdQueue[T]{entry: entry}
	b.world.cmds = append(b.world.cmds, q)
	b.world.cmdsByType[entry.Type] = q
	b.world.inputs[entry.Type] = q
	b.world.inputs[reflect.PointerTo(entry.Type)] = q

	return nil
}

// Command declares an inbound message. Exactly one system must hold Cmds[T] for it. It takes
// From; the default is Players.
func Command[T any](opts ...Option) Part {
	return commandPart[T]{opts: opts}
}

type eventPart[T any] struct {
	opts []Option
}

func (eventPart[T]) part() {}

func (p eventPart[T]) install(b *worldBuilder, module moduleRef, _ *StageName) error {
	entry, _, err := declare[T](b, module, KindEvent, p.opts)
	if err != nil {
		return err
	}

	stream := &eventStream[T]{entry: entry}
	b.world.events = append(b.world.events, stream)
	b.world.eventsByType[entry.Type] = stream

	return nil
}

// Event declares an outbound message, sent only if the tick commits. It takes About and To.
func Event[T any](opts ...Option) Part {
	return eventPart[T]{opts: opts}
}

type systemPart[S interface{ Run(Tick) }] struct {
	templates []S
	init      bool
}

func (systemPart[S]) part() {}

func (p systemPart[S]) install(b *worldBuilder, module moduleRef, stage *StageName) error {
	if len(p.templates) > 1 {
		return fmt.Errorf("%w: a system takes at most one template value, got %d", ErrInvalidSystem, len(p.templates))
	}

	var template S
	if len(p.templates) == 1 {
		template = p.templates[0]
	}

	pending := pendingSystem{
		module:   module,
		manifest: len(b.pending),
		init:     p.init,
		bind: func(s *World, name string) (*registeredSystem, error) {
			return bindSystem(s, name, template, p.init)
		},
	}

	if stage != nil {
		pending.stage, pending.staged = *stage, true
	}

	b.pending = append(b.pending, pending)

	return nil
}

// System registers a system. Its handle fields are its dependencies and its access set; any other
// field is configuration, taken from the optional init value and never changed afterwards.
// Systems run by stage, then module, then manifest order.
func System[S interface{ Run(Tick) }](init ...S) Part {
	return systemPart[S]{templates: init}
}

// Init registers a system that builds the state a run starts from. Init systems run at
// startup, where they see Tick number 0, and again at the start of the tick after a Reset, before
// that tick's systems. An Init system may hold table, singleton, Entities, Push, Res and Log
// handles only: what it does is the run's starting state, and no one is there to receive a signal,
// an event or a posted message from a world that is still being built. Init systems run in the
// same order as systems do.
func Init[S interface{ Run(Tick) }](init ...S) Part {
	return systemPart[S]{templates: init, init: true}
}

type stagePart struct {
	name  StageName
	parts []Part
}

func (stagePart) part() {}

func (p stagePart) install(b *worldBuilder, module moduleRef, stage *StageName) error {
	if stage != nil {
		return fmt.Errorf("%w: stage %q is nested inside stage %q", ErrInvalidSystem, p.name, *stage)
	}

	for _, part := range p.parts {
		if err := part.install(b, module, &p.name); err != nil {
			return err
		}
	}

	return nil
}

// Stage assigns the systems among parts to a named stage. A world that uses stages lists them, in
// run order, in Options.Stages; every system then runs by stage, then module, then manifest
// order. Parts that are not systems are declared as if Stage were not there.
func Stage(name StageName, parts ...Part) Part {
	return stagePart{name: name, parts: parts}
}
