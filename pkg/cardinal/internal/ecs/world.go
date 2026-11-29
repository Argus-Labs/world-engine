package ecs

import (
	"math/bits"

	"github.com/argus-labs/world-engine/pkg/assert"
	cardinalv1 "github.com/argus-labs/world-engine/proto/gen/go/worldengine/cardinal/v1"
	"github.com/rotisserie/eris"
	"google.golang.org/protobuf/proto"
)

// World represents the root ECS state.
type World struct {
	state               *worldState
	initialized         bool                              // True once Init has completed; reset to false by Reset
	systems             [4][]systemMetadata               // Systems for each phase (PreUpdate, Update, PostUpdate, Init)
	systemEvents        systemEventManager                // Manages system events
	onComponentRegister func(name string, zero any) error // Callback invoked on component registration
}

// NewWorld creates a new World instance.
func NewWorld() *World {
	return &World{
		state:        newWorldState(),
		systemEvents: newSystemEventManager(),
	}
}

// Init runs init systems once.
func (w *World) Init() {
	assert.That(!w.initialized, "Init called when world is already initialized")

	w.state.beginTick()
	defer w.state.endTick()

	for _, system := range w.systems[Init] {
		system.fn()
	}

	w.initialized = true
}

// Tick executes the registered systems in order: PreUpdate, Update, PostUpdate.
// System events are cleared after each tick.
func (w *World) Tick() {
	assert.That(w.initialized, "Tick called before initialization")

	w.state.beginTick()
	defer w.state.endTick()
	defer w.systemEvents.clear()

	for _, phase := range []Phase{PreUpdate, Update, PostUpdate} {
		for _, system := range w.systems[phase] {
			system.fn()
		}
	}
}

// BeginTick marks the start of a tick or isolated system run so freed component slots are
// quarantined until EndTick (outside release builds).
func (w *World) BeginTick() {
	w.state.beginTick()
}

// EndTick flushes quarantined slots freed during the tick, panicking (outside release builds) if
// any freed slot was mutated through a stale *T pointer after removal or entity destruction.
func (w *World) EndTick() {
	w.state.endTick()
}

// SetCheckAliases toggles shared slice/map/pointer alias detection on ToProto.
func (w *World) SetCheckAliases(enabled bool) {
	w.state.checkAliases = enabled
}

// CheckNoAliases scans all components containing mutable reference types and returns an error if
// any two component fields share a backing slice, map, or pointer target.
func (w *World) CheckNoAliases() error {
	return w.state.checkNoAliases()
}

// ClearSystemEvents drops every pending system event, as Tick does when it returns.
func (w *World) ClearSystemEvents() {
	w.systemEvents.clear()
}

// Reset clears the world state back to its initial empty state.
// Components remain registered (keeping caller Store handles valid) while all entities and
// component instances are cleared.
func (w *World) Reset() {
	w.state.reset()
	w.systemEvents.clear()
	w.initialized = false
}

// Schedules returns the systems for all execution phases.
func (w *World) Schedules() []ScheduleInfo {
	schedules := make([]ScheduleInfo, 4)
	for phase := range 4 {
		systems := make([]SystemInfo, len(w.systems[phase]))
		for i, sys := range w.systems[phase] {
			systems[i] = SystemInfo{
				ID:   i,
				Name: sys.name,
			}
		}

		schedules[phase] = ScheduleInfo{Phase: Phase(phase), Systems: systems}
	}

	return schedules
}

// LiveEntityIDs returns the IDs currently alive in the world in ascending entity-index order.
// This exists only for testing helpers such as DST and e2e fuzzing.
func (w *World) LiveEntityIDs() []EntityID {
	w.state.mu.Lock()
	defer w.state.mu.Unlock()

	ids := make([]EntityID, 0)

	for index, rec := range w.state.entities {
		if !rec.alive {
			continue
		}

		ids = append(ids, newEntityID(uint32(index), rec.generation))
	}

	return ids
}

// OnComponentRegister sets the callback invoked when a component type is registered.
func (w *World) OnComponentRegister(callback func(name string, zero any) error) {
	w.onComponentRegister = callback
}

// -------------------------------------------------------------------------------------------------
// Serialization methods
// -------------------------------------------------------------------------------------------------

// ToProto captures the world with MessagePack component payloads. Call only while the tick owns it.
func (w *World) ToProto() (*cardinalv1.WorldState, error) {
	return w.state.toProto()
}

// FromProto populates the World's state from a proto message.
// This should only be called after the World has been properly initialized with components registered.
func (w *World) FromProto(pb *cardinalv1.WorldState) error {
	return w.state.fromProto(pb)
}

// EncodeState appends a serialized WorldState for test harnesses and serializability checks.
// Like snapshot production, it fails fast if a component cannot be encoded.
func (w *World) EncodeState(buf []byte) []byte {
	state, err := w.ToProto()
	if err != nil {
		panic(err)
	}

	data, err := proto.MarshalOptions{}.MarshalAppend(buf, state)
	if err != nil {
		panic(err)
	}

	return data
}

// -------------------------------------------------------------------------------------------------
// Test helpers
// -------------------------------------------------------------------------------------------------

// CheckWorld checks structural ECS invariants that must always hold regardless of game logic.
func (w *World) CheckWorld() error {
	ws := w.state

	if len(ws.stores) != int(ws.components.nextID) {
		return eris.Errorf("stores len %d != components nextID %d", len(ws.stores), ws.components.nextID)
	}

	expectedPerStore := make([]map[uint32]struct{}, len(ws.stores))
	for cid := range ws.stores {
		expectedPerStore[cid] = make(map[uint32]struct{})
	}

	liveCount, err := ws.checkEntitiesInvariants(expectedPerStore)
	if err != nil {
		return err
	}

	if err := ws.checkFreeHeapInvariants(liveCount); err != nil {
		return err
	}

	// Check every store's slabs, freelist, quarantine, sparse pages, and 2-level presence bitset.
	for cid, store := range ws.stores {
		if err := store.checkInvariants(expectedPerStore[cid]); err != nil {
			return err
		}
	}

	return nil
}

func (ws *worldState) checkEntitiesInvariants(expectedPerStore []map[uint32]struct{}) (int, error) {
	liveCount := 0

	for index, rec := range ws.entities {
		if rec.generation == 0 {
			return 0, eris.Errorf("index %d has generation 0", index)
		}

		idx := uint32(index)

		if !rec.alive {
			if err := ws.checkDeadEntityInvariants(index, idx, rec); err != nil {
				return 0, err
			}

			continue
		}

		liveCount++

		if err := ws.collectEntityMask(index, idx, rec.mask, expectedPerStore); err != nil {
			return 0, err
		}

		if err := ws.checkExtraMaskInvariants(idx, expectedPerStore); err != nil {
			return 0, err
		}
	}

	return liveCount, nil
}

func (ws *worldState) checkDeadEntityInvariants(index int, idx uint32, rec entityRecord) error {
	if rec.mask != 0 {
		return eris.Errorf("dead index %d has non-zero mask %x", index, rec.mask)
	}

	if ws.extraMasks != nil {
		if _, exists := ws.extraMasks[idx]; exists {
			return eris.Errorf("dead index %d still in extraMasks", index)
		}
	}

	return nil
}

func (ws *worldState) collectEntityMask(
	index int, idx uint32, mask uint64, expectedPerStore []map[uint32]struct{},
) error {
	for m := mask; m != 0; {
		cid := bits.TrailingZeros64(m)
		m &= m - 1

		if cid >= len(ws.stores) {
			return eris.Errorf("entity %d mask bit %d out of range", index, cid)
		}

		expectedPerStore[cid][idx] = struct{}{}
	}

	return nil
}

func (ws *worldState) checkExtraMaskInvariants(idx uint32, expectedPerStore []map[uint32]struct{}) error {
	if ws.extraMasks == nil {
		return nil
	}

	bm, exists := ws.extraMasks[idx]
	if !exists {
		return nil
	}

	if bm.Count() == 0 {
		return eris.Errorf("entity %d has empty extraMasks entry", idx)
	}

	var rangeErr error

	bm.Range(func(cid uint32) {
		if rangeErr != nil {
			return
		}

		if cid < 64 {
			rangeErr = eris.Errorf("extraMasks holds cid %d < 64", cid)
			return
		}

		if int(cid) >= len(ws.stores) {
			rangeErr = eris.Errorf("entity %d extraMask cid %d out of range", idx, cid)
			return
		}

		expectedPerStore[cid][idx] = struct{}{}
	})

	return rangeErr
}

func (ws *worldState) checkFreeHeapInvariants(liveCount int) error {
	freeSeen := make(map[uint32]struct{}, len(ws.free))
	for i, index := range ws.free {
		if _, dup := freeSeen[index]; dup {
			return eris.Errorf("duplicate free index %d", index)
		}

		freeSeen[index] = struct{}{}

		if int(index) >= len(ws.entities) {
			return eris.Errorf("free index %d beyond entity table", index)
		}

		if ws.entities[index].alive {
			return eris.Errorf("index %d is both free and alive", index)
		}

		if i > 0 {
			parent := (i - 1) / 2
			if ws.free[parent] > index {
				return eris.Errorf("free min-heap violated at %d", i)
			}
		}
	}

	if len(ws.entities) != liveCount+len(ws.free) {
		return eris.Errorf("entity table has %d entries but live=%d + free=%d",
			len(ws.entities), liveCount, len(ws.free))
	}

	return nil
}
