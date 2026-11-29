package ecs

import (
	"math/bits"
	"testing"

	"github.com/argus-labs/world-engine/pkg/assert"
	cardinalv1 "github.com/argus-labs/world-engine/proto/gen/go/worldengine/cardinal/v1"
	"github.com/stretchr/testify/require"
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

	for _, system := range w.systems[Init] {
		system.fn()
	}

	w.initialized = true
}

// Tick executes the registered systems in order: PreUpdate, Update, PostUpdate.
// System events are cleared after each tick.
func (w *World) Tick() {
	assert.That(w.initialized, "Tick called before initialization")

	defer w.systemEvents.clear()

	for _, phase := range []Phase{PreUpdate, Update, PostUpdate} {
		for _, system := range w.systems[phase] {
			system.fn()
		}
	}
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
func (w *World) CheckWorld(t *testing.T) {
	t.Helper()

	ws := w.state

	require.Len(t, ws.stores, int(ws.components.nextID), "stores len != components nextID")

	expectedPerStore := make([]map[uint32]struct{}, len(ws.stores))
	for cid := range ws.stores {
		expectedPerStore[cid] = make(map[uint32]struct{})
	}

	liveCount := 0

	for index, rec := range ws.entities {
		require.NotEqual(t, uint32(0), rec.generation, "index %d has generation 0", index)

		idx := uint32(index)
		if !rec.alive {
			require.Zero(t, rec.mask, "dead index %d has non-zero mask %x", index, rec.mask)

			if ws.extraMasks != nil {
				_, exists := ws.extraMasks[idx]
				require.False(t, exists, "dead index %d still in extraMasks", index)
			}

			continue
		}

		liveCount++

		for m := rec.mask; m != 0; {
			cid := bits.TrailingZeros64(m)
			m &= m - 1

			require.Less(t, cid, len(ws.stores), "entity %d mask bit %d out of range", index, cid)
			expectedPerStore[cid][idx] = struct{}{}
		}

		if ws.extraMasks != nil {
			if bm, exists := ws.extraMasks[idx]; exists {
				require.Positive(t, bm.Count(), "entity %d has empty extraMasks entry", index)
				bm.Range(func(cid uint32) {
					require.GreaterOrEqual(t, cid, uint32(64), "extraMasks holds cid %d < 64", cid)
					require.Less(t, int(cid), len(ws.stores), "entity %d extraMask cid %d out of range", index, cid)
					expectedPerStore[cid][idx] = struct{}{}
				})
			}
		}
	}

	// Free heap must contain every dead index exactly once and satisfy the min-heap invariant.
	freeSeen := make(map[uint32]struct{}, len(ws.free))
	for i, index := range ws.free {
		_, dup := freeSeen[index]
		require.False(t, dup, "duplicate free index %d", index)
		freeSeen[index] = struct{}{}

		require.Less(t, int(index), len(ws.entities), "free index %d beyond entity table", index)
		require.False(t, ws.entities[index].alive, "index %d is both free and alive", index)

		if i > 0 {
			parent := (i - 1) / 2
			require.LessOrEqual(t, ws.free[parent], index, "free min-heap violated at %d", i)
		}
	}

	require.Len(t, ws.entities, liveCount+len(ws.free),
		"entity table has %d entries but live=%d + free=%d", len(ws.entities), liveCount, len(ws.free))

	// Check every store's slabs, freelist, sparse pages, and 2-level presence bitset.
	for cid, store := range ws.stores {
		store.checkInvariants(t, expectedPerStore[cid])
	}
}
