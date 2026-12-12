package cardinal

import (
	"cmp"
	"fmt"
	"reflect"
	"slices"
	"time"
)

// ShardOptions configures a Shard.
type ShardOptions struct {
	// TickRate is fixed ticks per second, at most MaxTickRate. Zero means DefaultTickRate.
	TickRate int
	// Stages lists the shard's stages in run order. Leave it empty for a shard whose systems use
	// no Stage: they then run in plain manifest order.
	Stages []StageName
	// Genesis is the simulated time of tick 0, for Tick.Time. Zero means the Unix epoch.
	Genesis time.Time
}

// Shard is a deterministic in-memory game shard. It is not safe for concurrent use: one goroutine
// drives it, one call at a time.
type Shard struct {
	dt      time.Duration
	genesis int64
	tickNum TickNum
	digest  uint64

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
	// inputs maps the type of an Input.Body to where it is delivered.
	inputs map[reflect.Type]inputTarget

	systems []*registeredSystem
	inits   []*registeredSystem

	replies []Reply
	changes ChangeSet
	busy    bool
	// rejection is where replyError looks for a RejectionError in an error chain.
	rejection *RejectionError
}

// NewShard builds a shard from module manifests. It validates every type, binds every system,
// fixes the schedule, checks that no signal can be lost, and runs the Init systems to produce the
// genesis state.
func NewShard(opts ShardOptions, mods ...ModuleDef) (*Shard, error) {
	dt, err := TickInterval(opts.TickRate)
	if err != nil {
		return nil, err
	}

	tx := &txState{}
	s := &Shard{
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
		inputs:           make(map[reflect.Type]inputTarget),
	}

	if !opts.Genesis.IsZero() {
		s.genesis = opts.Genesis.UnixNano()
	}

	if err := immutableLayoutChecked(); err != nil {
		return nil, err
	}

	b := &shardBuilder{shard: s, plans: newPlanBuilder()}
	if err := b.installModules(mods); err != nil {
		return nil, err
	}

	if err := b.bindSystems(opts.Stages); err != nil {
		return nil, err
	}

	if err := s.runInit(); err != nil {
		return nil, err
	}

	return s, nil
}

func (b *shardBuilder) installModules(mods []ModuleDef) error {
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
func (b *shardBuilder) bindSystems(stages []StageName) error {
	s := b.shard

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
					"%w: %q, used by %s, is not in ShardOptions.Stages",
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
// and are not reported in any ChangeSet.
func (s *Shard) runInit() error {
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

func (s *Shard) tickAt(n TickNum) Tick {
	return Tick{Number: n, dt: s.dt, genesis: s.genesis}
}

// TickNum returns the number of the most recently committed tick. A new shard is at tick 0.
func (s *Shard) TickNum() TickNum {
	return s.tickNum
}

// Digest returns the digest of the shard's current state: the tick number, the entity store with
// its generations, owners and free-list order, every table's rows in dense order, and every
// singleton. It is a function of the state alone, however the shard got there, and is the same
// in every process on the 64-bit little-endian platforms the engine runs on (amd64, arm64). It is
// kept up to date as ticks commit, at a cost proportional to what changed.
func (s *Shard) Digest() uint64 {
	return s.digest
}

// Schedule returns the systems in the order Tick runs them, with their stages and access sets.
func (s *Shard) Schedule() []ScheduledSystem {
	return describeSystems(s.systems)
}

// InitSchedule returns the Init systems in the order NewShard ran them.
func (s *Shard) InitSchedule() []ScheduledSystem {
	return describeSystems(s.inits)
}

// Schema returns every registered type, in manifest order, with the options it was declared with.
func (s *Shard) Schema() []SchemaEntry {
	out := make([]SchemaEntry, len(s.schema))
	for i, entry := range s.schema {
		out[i] = *entry
	}

	return out
}

// Tick runs one tick: it delivers the inputs, runs every system in schedule order, and commits.
//
// If a system panics, Tick returns an *AbortError, which unwraps to ErrTickAborted, and the shard
// is exactly as it was before the call: same state, same tick number, same digest. Calling Tick
// again is safe.
func (s *Shard) Tick(in TickInput) (TickResult, error) {
	return s.tick(in, s.systems)
}

// TickSystem runs one tick in which only the named system runs. It is for tests that exercise a
// system against prepared state; a command for any other system is replied to with ErrUnhandled.
func (s *Shard) TickSystem(name string, in TickInput) (TickResult, error) {
	i := slices.IndexFunc(s.systems, func(sys *registeredSystem) bool { return sys.name == name })
	if i < 0 {
		return TickResult{}, fmt.Errorf("%w: %s", ErrUnknownSystem, name)
	}

	return s.tick(in, s.systems[i:i+1])
}

func (s *Shard) tick(in TickInput, systems []*registeredSystem) (TickResult, error) {
	s.enter()
	defer s.leave()

	s.admit(in.Inputs)

	tick := s.tickAt(s.tickNum + 1)

	for _, sys := range systems {
		if err := s.runSystem(sys, tick); err != nil {
			s.abort()
			return TickResult{}, err
		}
	}

	s.tickNum = tick.Number
	s.commit()

	return TickResult{Tick: s.tickNum, Changes: s.changes, Replies: s.replies, Digest: s.digest}, nil
}

// enter refuses a call made from inside a system, where it would corrupt the running tick.
func (s *Shard) enter() {
	if s.busy {
		panic("cardinal: the shard was called from inside a system")
	}

	s.busy = true
}

func (s *Shard) leave() {
	s.busy = false
}

// admit clears what the last tick left in the buffers and delivers this tick's inputs.
func (s *Shard) admit(inputs []Input) {
	for _, sig := range s.signals {
		sig.reset()
	}

	for _, ev := range s.events {
		ev.truncate(0)
	}

	s.replies = slices.Grow(s.replies[:0], len(inputs))[:len(inputs)]

	for i := range inputs {
		in := &inputs[i]
		reply := &s.replies[i]
		*reply = Reply{Seq: in.Seq, Sender: in.Sender, Code: CodeOK}

		target, ok := s.inputs[reflect.TypeOf(in.Body)]

		switch {
		case !ok:
			refuse(reply, CodeUnknown, "unknown input type", ErrUnknownInput)
		case target.senders()&in.Sender.kind() == 0:
			refuse(reply, CodeForbidden, "sender is not allowed", ErrSenderNotAllowed)
		default:
			target.admit(in.Sender, in.Body, i)
		}
	}
}

// commit ends a tick: it settles what changed, removes deleted rows, frees destroyed entities,
// and builds the ChangeSet and the digest.
func (s *Shard) commit() {
	cs := &s.changes
	cs.Tick = s.tickNum
	cs.Tables = cs.Tables[:0]
	cs.Singletons = cs.Singletons[:0]
	cs.Events = cs.Events[:0]

	s.ents.commit(true)
	cs.Spawned = s.ents.spawnedOut
	cs.Destroyed = s.ents.destroyedOut

	for _, tbl := range s.tables {
		tbl.commit(true)

		if change, ok := tbl.base().change(); ok {
			cs.Tables = append(cs.Tables, change)
		}
	}

	for _, cell := range s.singletons {
		if cell.commit() {
			base := cell.base()
			cs.Singletons = append(
				cs.Singletons,
				SingletonChange{Name: base.entry.Name, Entry: base.entry, Ptr: base.ptr},
			)
		}
	}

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

// commitSetup commits writes made outside a tick. It reports nothing, and leaves alone the lists
// the last TickResult still points at.
func (s *Shard) commitSetup() {
	s.ents.commit(false)

	for _, tbl := range s.tables {
		tbl.commit(false)
	}

	for _, cell := range s.singletons {
		cell.commit()
	}

	s.digest = s.computeDigest()
}

// abort undoes the running tick: every written row goes back to its tick-start shadow, rows and
// entity slots added since are dropped, deletes and destroys are unmarked, and the signal, event
// and command buffers are emptied. The digest is untouched, because only a commit changes it.
func (s *Shard) abort() {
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

	tx := s.tx
	tx.inSavepoint, tx.inEach, tx.track = false, false, false
	tx.updating = 0
	tx.log = tx.log[:0]
	tx.sysMut = tx.sysMut[:0]
	tx.imaged = tx.imaged[:0]
}

// computeDigest combines the parts of the digest. Each part is kept up to date by its owner, so
// this costs one step per table and singleton, not per row. The parts are summed, each already
// keyed by its wire name, so the result does not depend on the order types were registered in.
func (s *Shard) computeDigest() uint64 {
	sum := s.ents.digest()

	for _, tbl := range s.tables {
		sum += tbl.base().digest()
	}

	for _, cell := range s.singletons {
		sum += cell.base().digest()
	}

	return finishDigest(s.tickNum, sum)
}

func finishDigest(tick TickNum, sum uint64) uint64 {
	return fold(sum^fold(uint64(tick)^hashK0, hashK1), hashK3)
}

// RecomputeDigest computes the digest from scratch, reading every row. It always equals Digest;
// tests and fuzzers call it to check that the incremental digest has not drifted.
func (s *Shard) RecomputeDigest() uint64 {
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

	return finishDigest(s.tickNum, sum)
}

// DroppedWrites returns how many Set calls were ignored because their entity was not alive. It is
// a diagnostic counter, not state.
func (s *Shard) DroppedWrites() uint64 {
	return s.tx.deadWrites
}
