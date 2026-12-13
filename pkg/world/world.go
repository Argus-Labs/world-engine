package world

import (
	"cmp"
	"fmt"
	"log/slog"
	"reflect"
	"slices"
	"time"
)

// Options configures a [World]. The zero value uses the default tick rate and genesis time.
type Options struct {
	// TickRate is fixed ticks per second, at most MaxTickRate. Zero means DefaultTickRate.
	TickRate int
	// Stages lists the world's stages in run order. Leave it empty for a world whose systems use
	// no Stage: they then run in plain manifest order.
	Stages []StageName
	// Genesis is the simulated time of tick 0, for Tick.Time. Zero means the Unix epoch.
	Genesis time.Time
	// Log receives what systems write through their Log handles. Nil discards it, at no cost.
	Log slog.Handler
	// Observer is told when each tick, each system and each commit begins and ends, so that the
	// host can time them. Nil means no one is told, at no cost.
	Observer Observer
	// Outbox bounds what the world may post to each destination: see OutboxLimits. The zero value
	// bounds nothing.
	Outbox OutboxLimits
}

// World holds the state and systems of one deterministic simulation.
// Use [New] to create a world and drive it from one goroutine at a time.
type World struct {
	// Only a fresh world can be run as a server. In-memory use consumes the
	// manifest instead, so Run can never silently discard edits or ticks.
	pending []ModuleDef
	initErr error

	dt      time.Duration
	genesis int64
	tickNum TickNum
	digest  uint64
	// initPending is set by a tick that reset the run: the next tick starts with the Init systems.
	// It is state, so that a world restored between the two ticks still runs them.
	initPending bool

	tx   *txState
	ents *entityStore

	schema []*SchemaEntry
	byType map[reflect.Type]*SchemaEntry
	byName map[string]*SchemaEntry

	tables           []anyTable
	tablesByType     map[reflect.Type]anyTable
	singletons       []anySingleton
	singletonsByType map[reflect.Type]anySingleton
	signals          []anySignal
	signalsByType    map[reflect.Type]anySignal
	cmds             []anyCmdQueue
	cmdsByType       map[reflect.Type]anyCmdQueue
	events           []anyEventStream
	eventsByType     map[reflect.Type]anyEventStream
	queues           []anyQueue
	queuesByType     map[reflect.Type]anyQueue
	outboxes         []anyOutbox
	outboxesByType   map[reflect.Type]anyOutbox
	// limit enforces Options.Outbox. It is nil when the options set no limit.
	limit *limiter
	// acks are the IDs this tick's OutboxAck inputs named. The commit removes those entries.
	acks            []OutboxID
	resources       []*resource
	resourcesByType map[reflect.Type]*resource
	// inputs maps the type of an Input.Body, a registered type or a pointer to one, to where it is
	// delivered.
	inputs map[reflect.Type]inputTarget
	log    *logSink

	systems []*registeredSystem
	inits   []*registeredSystem

	replies []Reply
	changes ChangeSet
	busy    bool
	// loading is set while Load reads its source, when a view of this world must not be read.
	loading bool
	// rejection is where replyError looks for a RejectionError in an error chain.
	rejection *RejectionError

	observer Observer
	// observerPanics counts the panics recovered from the observer; observerPanic is the last one.
	observerPanics uint64
	observerPanic  any
}

// New creates a world. Call [World.Run] to serve it, or advance it in memory
// with [World.Tick]. The first in-memory operation initializes the simulation
// with default options. Tick and TickSystem return initialization errors.
// Other state access panics on an invalid manifest. For explicit
// validation before reading or editing state, use [NewWithOptions].
func New(mods ...ModuleDef) *World {
	return &World{pending: append([]ModuleDef{}, mods...)}
}

// NewWithOptions builds and validates an in-memory world immediately. It
// binds the systems, fixes the schedule and runs Init to produce genesis.
func NewWithOptions(opts Options, mods ...ModuleDef) (*World, error) {
	s := &World{}
	if err := s.build(opts, mods); err != nil {
		return nil, err
	}

	return s, nil
}

// Run is the game binary's entry point. It serves players until shutdown, or
// handles the command-line mode (replay, schedule or version), then exits with
// the corresponding status. Call it on a fresh world built with the game's
// generated WireModules. In-memory worlds cannot be switched to serving.
func (s *World) Run() {
	if s.pending == nil {
		panic("world: call Run on a fresh world before accessing the simulation")
	}

	var run func(...ModuleDef)

	for _, mod := range s.pending {
		if mod.runServer == nil {
			continue
		}

		if run != nil {
			panic("world: multiple servers configured, use WireModules once for the whole game")
		}

		run = mod.runServer
	}

	if run == nil {
		panic("world: no server configured, return WireModules(...) from the game's Modules function")
	}

	run(s.pending...)
}

func (s *World) initialize() error {
	if s.pending != nil {
		s.initErr = s.build(Options{}, s.pending)
	}

	return s.initErr
}

// State accessors require a valid manifest. Build in place because the
// registered systems and handles refer back to this exact world.
func (s *World) ready() {
	if err := s.initialize(); err != nil {
		panic(err)
	}
}

func (s *World) build(opts Options, mods []ModuleDef) error {
	dt, err := TickInterval(opts.TickRate)
	if err != nil {
		return err
	}

	tx := &txState{}
	*s = World{
		dt:               dt,
		tx:               tx,
		ents:             newEntityStore(tx),
		byType:           make(map[reflect.Type]*SchemaEntry),
		byName:           make(map[string]*SchemaEntry),
		tablesByType:     make(map[reflect.Type]anyTable),
		singletonsByType: make(map[reflect.Type]anySingleton),
		signalsByType:    make(map[reflect.Type]anySignal),
		cmdsByType:       make(map[reflect.Type]anyCmdQueue),
		eventsByType:     make(map[reflect.Type]anyEventStream),
		queuesByType:     make(map[reflect.Type]anyQueue),
		outboxesByType:   make(map[reflect.Type]anyOutbox),
		resourcesByType:  make(map[reflect.Type]*resource),
		inputs:           make(map[reflect.Type]inputTarget),
		log:              &logSink{handler: opts.Log},
		observer:         opts.Observer,
	}

	if !opts.Genesis.IsZero() {
		s.genesis = opts.Genesis.UnixNano()
	}

	// Every world takes acknowledgements, with or without an outbox: see OutboxAck.
	s.inputs[reflect.TypeFor[OutboxAck]()] = ackTarget{world: s}
	s.inputs[reflect.TypeFor[*OutboxAck]()] = ackTarget{world: s}

	b := &worldBuilder{world: s, plans: newPlanBuilder()}
	if err := b.installModules(mods); err != nil {
		return err
	}

	// Before the systems bind: a Post takes the limiter with it.
	if s.limit, err = newLimiter(opts.Outbox, s.Schema()); err != nil {
		return err
	}

	if err := b.bindSystems(opts.Stages); err != nil {
		return err
	}

	if err := s.runInit(); err != nil {
		return err
	}

	return nil
}

func (b *worldBuilder) installModules(mods []ModuleDef) error {
	seen := make(map[string]struct{}, len(mods))

	for i, mod := range mods {
		if mod.Name == "" {
			return ErrEmptyModuleName
		}

		if _, dup := seen[mod.Name]; dup {
			return fmt.Errorf("%w: %s", ErrDuplicateModule, mod.Name)
		}

		seen[mod.Name] = struct{}{}

		for _, part := range mod.parts {
			if err := part.install(b, moduleRef{name: mod.Name, index: i}, nil); err != nil {
				return err
			}
		}
	}

	return nil
}

// bindSystems binds the pending systems now that every type is known, orders them by stage, then
// module, then manifest position, and runs the startup checks.
func (b *worldBuilder) bindSystems(stages []StageName) error {
	s := b.world

	for _, p := range b.pending {
		sys, err := p.bind(s, p.module.name)
		if err != nil {
			return err
		}

		sys.stage = p.stage
		sys.moduleIdx, sys.manifestIdx = p.module.index, p.manifest

		switch {
		case p.staged:
			sys.stageIdx = slices.Index(stages, p.stage)
			if sys.stageIdx < 0 {
				return fmt.Errorf(
					"%w: %q, used by %s, is not in Options.Stages",
					ErrUnknownStage,
					p.stage,
					sys.name,
				)
			}
		case len(stages) > 0:
			return fmt.Errorf("%w: %s", ErrUnstagedSystem, sys.name)
		}

		if p.init {
			s.inits = append(s.inits, sys)
		} else {
			s.systems = append(s.systems, sys)
		}
	}

	for _, q := range s.cmds {
		if !q.hasHandler() {
			return fmt.Errorf("%w: %s", ErrCommandWithoutHandler, q.schema().Name)
		}
	}

	for _, q := range s.queues {
		if base := q.base(); !base.drained {
			return fmt.Errorf("%w: %s", ErrQueueWithoutDrainer, base.entry.Name)
		}
	}

	slices.SortStableFunc(s.systems, compareSystems)
	slices.SortStableFunc(s.inits, compareSystems)

	return checkSignals(s.systems)
}

func compareSystems(a, b *registeredSystem) int {
	return cmp.Or(
		cmp.Compare(a.stageIdx, b.stageIdx),
		cmp.Compare(a.moduleIdx, b.moduleIdx),
		cmp.Compare(a.manifestIdx, b.manifestIdx),
	)
}

// runInit runs the Init systems as the genesis transaction. Their writes are the state at tick 0
// and are not reported in any ChangeSet. After a reset they run again inside the next tick, where
// their writes are reported like any system's.
func (s *World) runInit() error {
	tick := s.tickAt(0)

	for _, sys := range s.inits {
		if err := s.runSystem(sys, tick); err != nil {
			s.abort()
			return fmt.Errorf("%w: %w", ErrInitFailed, err)
		}
	}

	s.commitSetup()

	return nil
}

func (s *World) tickAt(n TickNum) Tick {
	return Tick{Number: n, dt: s.dt, genesis: s.genesis}
}

// TickNum returns the number of the most recently committed tick. A new world is at tick 0.
func (s *World) TickNum() TickNum {
	s.ready()
	return s.tickNum
}

// Digest returns the digest of the world's current state: the tick number, the entity store with
// its generations, owners, parents, spawn order and free-list order, every table's rows in dense
// order, every singleton, every queue's items in order, and every outbox's messages with their IDs
// and destinations. Derived resources are not state and are not in it. It is a function of the
// state alone, however the world got there, and is the same in every process on the 64-bit
// little-endian platforms the engine runs on (amd64, arm64). It is kept up to date as ticks
// commit, at a cost proportional to what changed.
func (s *World) Digest() uint64 {
	s.ready()
	return s.digest
}

// Schedule returns the systems in the order Tick runs them, with their stages and access sets.
func (s *World) Schedule() []ScheduledSystem {
	s.ready()
	return describeSystems(s.systems)
}

// InitSchedule returns the Init systems in execution order.
func (s *World) InitSchedule() []ScheduledSystem {
	s.ready()
	return describeSystems(s.inits)
}

// Schema returns every registered type, in manifest order, with the options it was declared with.
func (s *World) Schema() []SchemaEntry {
	s.ready()

	out := make([]SchemaEntry, len(s.schema))
	for i, entry := range s.schema {
		out[i] = *entry
	}

	return out
}

// Tick advances one step, running every system in schedule order. Call Tick()
// for a step without inputs or pass one TickInput containing the batch.
//
// If a system panics, Tick returns an *AbortError, which unwraps to ErrTickAborted, and the world
// is exactly as it was before the call: same state, same tick number, same digest. Calling Tick
// again is safe.
//
// What an aborted Tick does not keep is the previous TickResult. Every call, aborted or not, reuses
// the buffers behind the last result's Replies and events: finish with the result of tick N before
// calling Tick for N+1, on the retry path too.
func (s *World) Tick(inputs ...TickInput) (TickResult, error) {
	if len(inputs) > 1 {
		return TickResult{}, fmt.Errorf("world: Tick accepts at most one TickInput, got %d", len(inputs))
	}

	if err := s.initialize(); err != nil {
		return TickResult{}, err
	}

	var in TickInput
	if len(inputs) == 1 {
		in = inputs[0]
	}

	return s.tick(in, s.systems, 0, false)
}

// TickSystem runs one tick in which only the named system runs. It is for tests that exercise a
// system against prepared state; a command for any other system is replied to with ErrUnhandled.
//
// Because the systems that would send it do not run, the input of a TickSystem tick may also hold,
// from HostIdentity, a value of any declared signal, External or not: the named system receives it
// as if an earlier system had sent it. Tick refuses such an input.
func (s *World) TickSystem(name string, in TickInput) (TickResult, error) {
	if err := s.initialize(); err != nil {
		return TickResult{}, err
	}

	i := slices.IndexFunc(s.systems, func(sys *registeredSystem) bool { return sys.name == name })
	if i < 0 {
		return TickResult{}, fmt.Errorf("%w: %s", ErrUnknownSystem, name)
	}

	return s.tick(in, s.systems[i:i+1], i, true)
}

// tick runs one tick over systems, which start at index first of the schedule. With lone set the
// tick is a TickSystem tick, whose inputs may hold signals that are not External.
func (s *World) tick(in TickInput, systems []*registeredSystem, first int, lone bool) (TickResult, error) {
	s.enter()
	defer s.leave()

	tick := s.tickAt(s.tickNum + 1)
	observed := s.observer != nil

	if observed {
		s.observeTickBegin(tick.Number)
	}

	s.admit(in.Inputs, lone)

	s.log.tick = tick.Number
	s.tx.tick = tick.Number
	s.tx.dead0 = s.tx.deadWrites

	// The tick after a reset starts by building the run's starting state again.
	inits := 0
	if s.initPending {
		inits = len(s.inits)
		systems = slices.Concat(s.inits, systems)
	}

	for i, sys := range systems {
		// An Init system is reported by its index among the Init systems.
		index, init := i, i < inits
		if !init {
			index = first + i - inits
		}

		if observed {
			s.observeSystemBegin(index, init)
		}

		err := s.runSystem(sys, tick)

		if observed {
			s.observeSystemEnd(index, init)
		}

		if err != nil {
			s.abort()
			// What a derived resource saw of the tick is gone from the tables.
			s.invalidateResources()

			if observed {
				s.observeTickEnd(tick.Number, TickAborted)
			}

			return TickResult{}, err
		}
	}

	s.tickNum = tick.Number
	// The Init systems have run if they were pending. An edit made between the reset and this tick
	// commits without a tick, and so leaves them pending.
	s.initPending = false

	if observed {
		s.observeCommitBegin()
	}

	s.commit()

	if observed {
		s.observeCommitEnd()
		s.observeTickEnd(tick.Number, TickCommitted)
	}

	return TickResult{Tick: s.tickNum, Changes: s.changes, Replies: s.replies, Digest: s.digest}, nil
}

// enter refuses a call made from inside a system, where it would corrupt the running tick.
func (s *World) enter() {
	s.ready()

	if s.busy {
		panic("world: the world was called from inside a system")
	}

	s.busy = true
}

func (s *World) leave() {
	s.busy = false
}

// admit clears what the last tick left in the buffers and delivers this tick's inputs.
func (s *World) admit(inputs []Input, lone bool) {
	for _, sig := range s.signals {
		sig.reset()
	}

	for _, ev := range s.events {
		ev.truncate(0)
	}

	s.acks = s.acks[:0]
	s.replies = slices.Grow(s.replies[:0], len(inputs))[:len(inputs)]

	for i := range inputs {
		in := &inputs[i]
		reply := &s.replies[i]
		*reply = Reply{Seq: in.Seq, Sender: in.Sender, Code: CodeOK}

		target, ok := s.inputs[reflect.TypeOf(in.Body)]
		if !ok && lone {
			target, ok = s.loneSignal(in)
		}

		switch {
		case !ok:
			refuse(reply, CodeUnknown, "unknown input type", ErrUnknownInput)
		case target.senders()&in.Sender.kind() == 0:
			refuse(reply, CodeForbidden, "sender is not allowed", ErrSenderNotAllowed)
		case !target.admit(in.Sender, in.Body, i):
			refuse(reply, CodeUnknown, "input body is a nil pointer", errNilInput)
		}
	}
}

// loneSignal finds the stream of a signal that is not External for an input of a TickSystem tick.
// Only the host may stand in for the system that would have sent it.
func (s *World) loneSignal(in *Input) (inputTarget, bool) {
	if in.Sender != HostIdentity || in.Body == nil {
		return nil, false
	}

	typ := reflect.TypeOf(in.Body)
	if typ.Kind() == reflect.Pointer {
		typ = typ.Elem()
	}

	sig, ok := s.signalsByType[typ]
	if !ok {
		return nil, false
	}

	return hostOnly{sig}, true
}

// hostOnly is a signal stream as an input target that takes values from the host alone, whatever
// the signal's From says: a signal that is not External has none.
type hostOnly struct{ anySignal }

func (hostOnly) senders() Senders { return Host }

// commit ends a tick: it settles what changed, removes deleted rows, frees destroyed entities,
// drops drained queue items, removes acknowledged outbox entries and keeps posted ones, and builds
// the ChangeSet and the digest. If a system requested a reset it then wipes the run instead: see
// commitState.
func (s *World) commit() {
	cs := &s.changes
	cs.Tick = s.tickNum
	cs.Reset = s.tx.reset
	cs.Tables = cs.Tables[:0]
	cs.Singletons = cs.Singletons[:0]
	cs.Queues = cs.Queues[:0]
	cs.Events = cs.Events[:0]
	cs.Outbox = cs.Outbox[:0]
	cs.OutboxAcked = cs.OutboxAcked[:0]

	s.commitState(cs)
	cs.Spawned = s.ents.spawnedOut
	cs.Destroyed = s.ents.destroyedOut

	for _, q := range s.cmds {
		q.finish(s.replies)
	}

	for _, ev := range s.events {
		if batch, ok := ev.batch(); ok {
			cs.Events = append(cs.Events, batch)
		}
	}

	s.digest = s.computeDigest()
}

// commitState commits the entity store, the tables, the singletons, the queues and the outboxes,
// and lists what changed in cs when it is not nil.
//
// A tick that requested a reset commits to the state a new world has before its Init systems run:
// no entities and no entity slots, empty tables, and every singleton and queue that is not
// PerWorld zero. The ones that are PerWorld commit as in any tick, and so does every outbox: a
// reset never drops a message. Derived resources are invalidated, and the next tick runs the Init
// systems first.
func (s *World) commitState(cs *ChangeSet) {
	report := cs != nil
	reset := s.tx.reset

	if reset {
		s.ents.commitReset(report)
	} else {
		s.ents.commit(report)
	}

	for _, tbl := range s.tables {
		if reset {
			tbl.commitReset(report)
		} else {
			tbl.commit(report)
		}

		if change, ok := tbl.base().change(); report && ok {
			cs.Tables = append(cs.Tables, change)
		}
	}

	s.commitCells(cs, reset)
	// A reset keeps every outbox: see Outbox. This is the one place that decides it.
	s.commitOutboxes(cs)

	if reset {
		s.invalidateResources()
		s.initPending = true
	}

	s.tx.reset = false
}

// commitCells commits the singletons and the queues. A reset empties the ones that belong to the
// run.
func (s *World) commitCells(cs *ChangeSet, reset bool) {
	report := cs != nil

	for _, cell := range s.singletons {
		base := cell.base()

		var changed bool
		if reset && !base.entry.PerWorld {
			changed = cell.commitReset()
		} else {
			changed = cell.commit()
		}

		if report && changed {
			cs.Singletons = append(
				cs.Singletons,
				SingletonChange{Name: base.entry.Name, Entry: base.entry, Ptr: base.ptr},
			)
		}
	}

	for _, q := range s.queues {
		base := q.base()

		if reset && !base.entry.PerWorld {
			q.commitReset(report)
		} else {
			q.commit(report)
		}

		if change, ok := base.change(); report && ok {
			cs.Queues = append(cs.Queues, change)
		}
	}
}

// commitSetup commits writes made outside a tick. It reports nothing, and leaves alone the lists
// the last TickResult still points at.
func (s *World) commitSetup() {
	s.commitState(nil)
	s.digest = s.computeDigest()
}

// abort undoes the running tick: every written row goes back to its tick-start shadow, rows and
// entity slots added since are dropped, deletes and destroys are unmarked, queues get back what
// was drained and lose what was pushed, outboxes lose what was posted and keep what was to be
// acknowledged, and the signal, event and command buffers are emptied. A requested reset is
// forgotten; a pending run of the Init systems stays pending. The digest is untouched, because
// only a commit changes it.
func (s *World) abort() {
	for _, tbl := range s.tables {
		tbl.abort()
	}

	for _, cell := range s.singletons {
		cell.abort()
	}

	s.ents.abort()

	for _, sig := range s.signals {
		sig.reset()
	}

	for _, ev := range s.events {
		ev.truncate(0)
	}

	for _, q := range s.cmds {
		q.reset()
	}

	for _, q := range s.queues {
		q.abort()
	}

	s.abortOutboxes()

	tx := s.tx
	tx.inSavepoint, tx.inEach, tx.track, tx.reset = false, false, false, false
	tx.updating = 0
	tx.deadWrites = tx.dead0
	tx.log = tx.log[:0]
	tx.sysMut = tx.sysMut[:0]
	tx.imaged = tx.imaged[:0]
}

// computeDigest combines the parts of the digest. Each part is kept up to date by its owner, so
// this costs one step per table and singleton, not per row. The parts are summed, each already
// keyed by its wire name, so the result does not depend on the order types were registered in.
func (s *World) computeDigest() uint64 {
	sum := s.ents.digest()

	for _, tbl := range s.tables {
		sum += tbl.base().digest()
	}

	for _, cell := range s.singletons {
		sum += cell.base().digest()
	}

	for _, q := range s.queues {
		sum += q.base().digest()
	}

	for _, box := range s.outboxes {
		sum += box.base().digest()
	}

	return finishDigest(s.tickNum, s.initPending, sum)
}

func finishDigest(tick TickNum, initPending bool, sum uint64) uint64 {
	head := mix(hashK0, uint64(tick))
	if initPending {
		head = mix(head, 1)
	}

	return fold(sum^fold(head, hashK1), hashK3)
}

// RecomputeDigest computes the digest from scratch, reading every row. It always equals Digest;
// tests and fuzzers call it to check that the incremental digest has not drifted.
func (s *World) RecomputeDigest() uint64 {
	s.ready()
	es := s.ents
	saved := es.acc
	es.acc = es.scratchAcc()
	sum := es.digest()
	es.acc = saved

	for _, tbl := range s.tables {
		base := tbl.base()
		kept := base.acc
		base.acc = base.scratchAcc()
		sum += base.digest()
		base.acc = kept
	}

	for _, cell := range s.singletons {
		base := cell.base()
		kept := base.hash
		base.hash = base.scratchHash()
		sum += base.digest()
		base.hash = kept
	}

	for _, q := range s.queues {
		base := q.base()
		keptHash, keptPow := base.hash, base.pow
		base.hash, base.pow = q.scratch()
		sum += base.digest()
		base.hash, base.pow = keptHash, keptPow
	}

	for _, box := range s.outboxes {
		base := box.base()
		kept := base.acc
		base.acc = box.scratchAcc()
		sum += base.digest()
		base.acc = kept
	}

	return finishDigest(s.tickNum, s.initPending, sum)
}

// DroppedWrites returns how many Set and SpawnChild calls were ignored because their entity was
// not alive. It is a diagnostic counter, not state: it is in no digest, checkpoint or view. A
// command that is rejected and a tick that aborts take back what they counted.
func (s *World) DroppedWrites() uint64 {
	s.ready()
	return s.tx.deadWrites
}
