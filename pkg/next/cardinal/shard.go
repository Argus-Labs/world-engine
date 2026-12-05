package cardinal

import (
	"fmt"
	"reflect"
	"sync"
	"time"
)

// ShardOptions configures a Shard created by NewShard.
type ShardOptions struct {
	// TickRate is fixed ticks per second. Zero defaults to DefaultTickRate (20 Hz).
	TickRate int
	// Parallel enables concurrent execution of non-conflicting adjacent systems within a wave.
	Parallel bool
}

// TableChanges records every row upserted or deleted in one component table during a committed tick.
type TableChanges struct {
	Name       string
	Visibility Visibility
	Upserted   []Entity
	Deleted    []Entity
}

// EventBatch holds committed outbound events of one type emitted during a tick.
// Call Values() to materialize the events as []any (lazy so hot ticks incur zero boxing).
type EventBatch struct {
	Name  string
	Count int
	boxFn func() []any
}

// Values returns the committed events in deterministic emission order.
func (b EventBatch) Values() []any {
	if b.boxFn == nil {
		return nil
	}

	return b.boxFn()
}

// ChangeSet is the per-tick commit delta exposed for persistence and client diffing.
// Backing slices are reused on subsequent ticks; copy if retaining beyond the current tick.
type ChangeSet struct {
	Tick       TickNum
	Tables     []TableChanges
	Singletons []string
	Events     []EventBatch
}

// TickResult summarizes one executed tick.
type TickResult struct {
	Tick    TickNum
	Changes ChangeSet
}

// SchemaEntry describes one registered type in a shard.
type SchemaEntry struct {
	Name       string
	Kind       string
	Visibility Visibility
}

// Shard is a deterministic in-memory game shard runtime.
type Shard struct {
	tickRate  time.Duration
	parallel  bool
	tickNum   TickNum
	tickEpoch uint64

	entities *entityStore

	claimedTypes map[reflect.Type]string
	claimedNames map[string]reflect.Type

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

	systems []*registeredSystem
	waves   []wave

	commitTables     []TableChanges
	commitSingletons []string
	commitEvents     []EventBatch
	lastChanges      ChangeSet
}

// NewShard validates all module manifests, reflects over systems once, derives access sets and
// parallel waves, and returns a ready-to-tick Shard.
func NewShard(opts ShardOptions, mods ...ModuleDef) (*Shard, error) {
	rate := opts.TickRate
	if rate <= 0 {
		rate = DefaultTickRate
	}

	s := &Shard{
		tickRate:         time.Second / time.Duration(rate),
		parallel:         opts.Parallel,
		entities:         newEntityStore(),
		claimedTypes:     make(map[reflect.Type]string),
		claimedNames:     make(map[string]reflect.Type),
		tablesByType:     make(map[reflect.Type]anyTable),
		singletonsByType: make(map[reflect.Type]anySingleton),
		signalsByType:    make(map[reflect.Type]anySignal),
		cmdsByType:       make(map[reflect.Type]anyCmdQueue),
		eventsByType:     make(map[reflect.Type]anyEventStream),
	}

	if err := s.registerModuleTypes(mods); err != nil {
		return nil, err
	}

	if err := s.registerModuleSystems(mods); err != nil {
		return nil, err
	}

	s.waves = buildWaves(s.systems)

	return s, nil
}

func (s *Shard) registerModuleTypes(mods []ModuleDef) error {
	seenModules := make(map[string]struct{}, len(mods))

	for _, mod := range mods {
		if mod.Name == "" {
			return ErrEmptyModuleName
		}

		if _, dup := seenModules[mod.Name]; dup {
			return fmt.Errorf("%w: %s", ErrDuplicateModule, mod.Name)
		}

		seenModules[mod.Name] = struct{}{}

		for _, part := range mod.parts {
			if part.isSystem() {
				continue
			}

			if err := part.register(s, mod.Name); err != nil {
				return err
			}
		}
	}

	return nil
}

func (s *Shard) registerModuleSystems(mods []ModuleDef) error {
	for _, mod := range mods {
		for _, part := range mod.parts {
			if !part.isSystem() {
				continue
			}

			if err := part.register(s, mod.Name); err != nil {
				return err
			}
		}
	}

	return nil
}

// Run starts a shard with default options. It panics if module registration fails.
// In this spike (networking out of scope), Run validates and constructs the shard and returns.
func Run(mods ...ModuleDef) {
	if _, err := NewShard(ShardOptions{}, mods...); err != nil {
		panic(err)
	}
}

func (s *Shard) claimType(goType reflect.Type, wireName string) error {
	if existing, dup := s.claimedTypes[goType]; dup {
		return fmt.Errorf("%w: %s already registered as %s", ErrDuplicateType, goType.String(), existing)
	}

	if existingType, dup := s.claimedNames[wireName]; dup {
		return fmt.Errorf("%w: wire name %s already claimed by %s", ErrDuplicateType, wireName, existingType.String())
	}

	s.claimedTypes[goType] = wireName
	s.claimedNames[wireName] = goType

	return nil
}

// TickNum returns the number of the most recently committed tick.
func (s *Shard) TickNum() TickNum {
	return s.tickNum
}

// LastChanges returns the ChangeSet produced by the most recently committed tick.
func (s *Shard) LastChanges() ChangeSet {
	return s.lastChanges
}

// Schedule returns the parallel execution waves as slices of system wire names.
func (s *Shard) Schedule() [][]string {
	out := make([][]string, len(s.waves))
	for i, w := range s.waves {
		names := make([]string, len(w.systems))
		for j, sys := range w.systems {
			names[j] = sys.name
		}

		out[i] = names
	}

	return out
}

// Schema returns every registered table, singleton, signal, command, and event.
func (s *Shard) Schema() []SchemaEntry {
	entries := make([]SchemaEntry, 0,
		len(s.tables)+len(s.singletons)+len(s.signals)+len(s.cmds)+len(s.events))

	for _, tbl := range s.tables {
		entries = append(entries, SchemaEntry{Name: tbl.name(), Kind: "component", Visibility: tbl.visibility()})
	}

	for _, cell := range s.singletons {
		entries = append(entries, SchemaEntry{Name: cell.name(), Kind: "singleton", Visibility: cell.visibility()})
	}

	for _, sig := range s.signals {
		entries = append(entries, SchemaEntry{Name: sig.name(), Kind: "signal"})
	}

	for _, cmd := range s.cmds {
		entries = append(entries, SchemaEntry{Name: cmd.name(), Kind: "command"})
	}

	for _, ev := range s.events {
		entries = append(entries, SchemaEntry{Name: ev.name(), Kind: "event"})
	}

	return entries
}

// Spawn creates an entity outside a tick (for bootstrap and test harnesses) and attaches
// the provided component values.
func (s *Shard) Spawn(owner Identity, components ...any) (Entity, error) {
	// Validate every component type before spawning so a bad type leaves no orphan entity.
	tables := make([]anyTable, len(components))

	for i, comp := range components {
		if comp == nil {
			return 0, fmt.Errorf("%w: nil component at index %d", ErrInvalidType, i)
		}

		goType := reflect.TypeOf(comp)
		tbl, ok := s.tablesByType[goType]

		if !ok {
			return 0, fmt.Errorf("%w: %s", ErrUnregisteredComponent, goType.String())
		}

		tables[i] = tbl
	}

	e := s.entities.spawn(owner)
	for i, comp := range components {
		if err := tables[i].setRaw(e, comp); err != nil {
			s.entities.destroyImmediate(e, s.tables)
			return 0, err
		}
	}

	return e, nil
}

// Destroy removes e and all its component rows immediately (outside a tick).
func (s *Shard) Destroy(e Entity) {
	s.entities.destroyImmediate(e, s.tables)
}

// Alive reports whether e is currently live in the shard.
func (s *Shard) Alive(e Entity) bool {
	return s.entities.isLive(e)
}

// Owner returns e's owning Identity, or "" if e is not live.
func (s *Shard) Owner(e Entity) Identity {
	return s.entities.owner(e)
}

// Enqueue queues cmd from sender for execution on the next Tick.
func (s *Shard) Enqueue(sender Identity, cmd any) (*CommandResult, error) {
	if cmd == nil {
		return nil, fmt.Errorf("%w: nil command", ErrUnregisteredCommand)
	}

	goType := reflect.TypeOf(cmd)

	q, ok := s.cmdsByType[goType]
	if !ok {
		return nil, fmt.Errorf("%w: %s", ErrUnregisteredCommand, goType.String())
	}

	return q.enqueueRaw(sender, cmd)
}

// EnqueueTyped queues a strongly-typed command T from sender without boxing into any.
func EnqueueTyped[T any](s *Shard, sender Identity, cmd T) (*CommandResult, error) {
	goType := reflect.TypeFor[T]()

	raw, ok := s.cmdsByType[goType]
	if !ok {
		return nil, fmt.Errorf("%w: %s", ErrUnregisteredCommand, goType.String())
	}

	q, ok := raw.(*cmdQueue[T])
	if !ok {
		return nil, fmt.Errorf("%w: %s", ErrInvalidType, goType.String())
	}

	return q.enqueue(sender, cmd), nil
}

// Tick executes one complete fixed tick in manifest order (running non-conflicting adjacent
// systems in parallel when ShardOptions.Parallel is true). If any system panics, the entire
// tick is rolled back and ErrTickPanicked is returned.
func (s *Shard) Tick() (TickResult, error) {
	nextTick := s.tickNum + 1
	s.tickEpoch++
	tick := Tick{Number: nextTick, dt: s.tickRate}

	s.beginTick(s.tickEpoch)

	for i := range s.waves {
		w := &s.waves[i]
		if panicErr := s.runWave(w, tick); panicErr != nil {
			s.rollbackTick(panicErr)
			return TickResult{}, panicErr
		}
	}

	changes := s.commitTick(nextTick)
	s.tickNum = nextTick
	s.lastChanges = changes

	return TickResult{
		Tick:    nextTick,
		Changes: changes,
	}, nil
}

func (s *Shard) beginTick(epoch uint64) {
	s.entities.recording = true
	s.entities.undo = s.entities.undo[:0]
	s.entities.tombstoned = s.entities.tombstoned[:0]

	for _, tbl := range s.tables {
		tbl.beginTick(epoch)
	}

	for _, cell := range s.singletons {
		cell.beginTick()
	}

	for _, sig := range s.signals {
		sig.beginTick()
	}

	for _, q := range s.cmds {
		q.swapForTick()
	}

	for _, ev := range s.events {
		ev.beginTick()
	}
}

func (s *Shard) runWave(w *wave, tick Tick) error {
	if !s.parallel || len(w.systems) == 1 {
		for _, sys := range w.systems {
			if err := runSystemSafe(sys, tick); err != nil {
				return err
			}

			sys.ctx.flush(s.tables)
		}

		return nil
	}

	errs := make([]error, len(w.systems))

	var wg sync.WaitGroup
	wg.Add(len(w.systems))

	for i, sys := range w.systems {
		go func(idx int, target *registeredSystem) {
			defer wg.Done()

			errs[idx] = runSystemSafe(target, tick)
		}(i, sys)
	}

	wg.Wait()

	for _, err := range errs {
		if err != nil {
			return err
		}
	}

	// Flush every system in deterministic manifest order.
	for _, sys := range w.systems {
		sys.ctx.flush(s.tables)
	}

	return nil
}

func runSystemSafe(sys *registeredSystem, tick Tick) error {
	var panicErr error

	func() {
		defer func() {
			if r := recover(); r != nil {
				panicErr = fmt.Errorf("%w in %s: %v", ErrTickPanicked, sys.name, r)
			}
		}()

		sys.run(tick)
	}()

	return panicErr
}

func (s *Shard) commitTick(tick TickNum) ChangeSet {
	s.entities.commitTick()

	s.commitTables = s.commitTables[:0]
	s.commitSingletons = s.commitSingletons[:0]
	s.commitEvents = s.commitEvents[:0]

	for _, tbl := range s.tables {
		if tc, ok := tbl.commitTick(); ok {
			s.commitTables = append(s.commitTables, tc)
		}
	}

	for _, cell := range s.singletons {
		if name, ok := cell.commitTick(); ok {
			s.commitSingletons = append(s.commitSingletons, name)
		}
	}

	for _, sig := range s.signals {
		sig.clearTick()
	}

	for _, q := range s.cmds {
		q.commitTick()
	}

	for _, ev := range s.events {
		if batch, ok := ev.commitTick(); ok {
			s.commitEvents = append(s.commitEvents, batch)
		}
	}

	return ChangeSet{
		Tick:       tick,
		Tables:     s.commitTables,
		Singletons: s.commitSingletons,
		Events:     s.commitEvents,
	}
}

func (s *Shard) rollbackTick(err error) {
	for _, sys := range s.systems {
		sys.ctx.discardOutputs()
	}

	for _, tbl := range s.tables {
		tbl.rollbackTick()
	}

	for _, cell := range s.singletons {
		cell.rollbackTick()
	}

	s.entities.rollbackTick()

	for _, sig := range s.signals {
		sig.clearTick()
	}

	for _, q := range s.cmds {
		q.rollbackTick(err)
	}

	for _, ev := range s.events {
		ev.rollbackTick()
	}
}

// Get reads component T for e from s.
func Get[T any](s *Shard, e Entity) (T, bool) {
	tbl, err := lookupTable[T](s)
	if err != nil {
		var zero T
		return zero, false
	}

	return tbl.get(e)
}

// Set inserts or replaces component T for e outside a tick (for bootstrap and tests).
func Set[T any](s *Shard, e Entity, v T) error {
	if !s.entities.isLive(e) {
		return ErrInvalidEntity
	}

	tbl, err := lookupTable[T](s)
	if err != nil {
		return err
	}

	tbl.set(e, v)

	return nil
}

// GetSingleton reads singleton T from s.
func GetSingleton[T any](s *Shard) (T, bool) {
	cell, err := lookupSingleton[T](s)
	if err != nil {
		var zero T
		return zero, false
	}

	return cell.get(), true
}

// SetSingleton replaces singleton T outside a tick (for bootstrap and tests).
func SetSingleton[T any](s *Shard, v T) error {
	cell, err := lookupSingleton[T](s)
	if err != nil {
		return err
	}

	cell.set(v)

	return nil
}

// SendSignal stages an intra-tick signal T for the next Tick (for isolated module tests and
// external host adapters).
func SendSignal[T any](s *Shard, v T) error {
	sig, err := lookupSignal[T](s)
	if err != nil {
		return err
	}

	sig.pending = append(sig.pending, v)

	return nil
}

// Events returns a copy of all events of type T emitted in the last committed tick.
func Events[T any](s *Shard) []T {
	goType := reflect.TypeFor[T]()

	raw, ok := s.eventsByType[goType]
	if !ok {
		return nil
	}

	stream, ok := raw.(*eventStream[T])
	if !ok || len(stream.committed) == 0 {
		return nil
	}

	out := make([]T, len(stream.committed))
	copy(out, stream.committed)

	return out
}
