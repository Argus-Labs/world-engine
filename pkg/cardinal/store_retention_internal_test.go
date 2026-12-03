package cardinal

import (
	"runtime"
	"slices"
	"strings"
	"testing"
	"unsafe"
	"weak"

	"github.com/argus-labs/world-engine/pkg/testutils"
	cardinalv1 "github.com/argus-labs/world-engine/proto/gen/go/worldengine/cardinal/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

type retainedPayload struct {
	Payload string
	Items   []string
	Meta    map[string]string
}

func (retainedPayload) Name() string { return "retained_payload" }

const retentionRows = 32

func newPayload(i int) (string, weak.Pointer[byte]) {
	payload := strings.Repeat(string(rune('a'+i%26)), 4<<10)
	return payload, weak.Make(unsafe.StringData(payload))
}

//go:noinline
func reachable(refs []weak.Pointer[byte]) int {
	runtime.GC()
	runtime.GC()

	n := 0

	for _, ref := range refs {
		if ref.Value() != nil {
			n++
		}
	}

	return n
}

//go:noinline
func newPayloadWorld(t *testing.T) (*World, *componentStore[retainedPayload], []EntityID, []weak.Pointer[byte]) {
	t.Helper()

	w := newBareWorld()
	payloads, err := w.tryRegisterComponent[retainedPayload]()
	require.NoError(t, err)
	compA, err := w.tryRegisterComponent[testutils.ComponentA]()
	require.NoError(t, err)

	ids := make([]EntityID, retentionRows)
	refs := make([]weak.Pointer[byte], retentionRows)

	for i := range retentionRows {
		payload, ref := newPayload(i)
		refs[i] = ref
		ids[i] = w.Create()
		_, err = payloads.Set(ids[i], retainedPayload{
			Payload: payload,
			Items:   []string{payload},
			Meta:    map[string]string{"k": payload},
		})
		require.NoError(t, err)

		if i%2 == 0 {
			_, err = compA.Set(ids[i], testutils.ComponentA{})
			require.NoError(t, err)
		}
	}

	return w, payloads, ids, refs
}

//go:noinline
func createWithNewPayload(t *testing.T, w *World, payloads *componentStore[retainedPayload]) weak.Pointer[byte] {
	t.Helper()

	payload, ref := newPayload(0)
	_, err := payloads.Set(w.Create(), retainedPayload{Payload: payload})
	require.NoError(t, err)

	return ref
}

func TestWorld_ReleasesRetiredComponents(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		retire func(t *testing.T, w *World, payloads *componentStore[retainedPayload], ids []EntityID)
	}{
		{
			name: "destroy",
			retire: func(t *testing.T, w *World, _ *componentStore[retainedPayload], ids []EntityID) {
				t.Helper()

				for _, id := range ids {
					require.True(t, w.Destroy(id))
				}
			},
		},
		{
			name: "remove component",
			retire: func(t *testing.T, _ *World, payloads *componentStore[retainedPayload], ids []EntityID) {
				t.Helper()

				for _, id := range ids {
					require.NoError(t, payloads.Remove(id))
				}
			},
		},
		{
			name: "reset",
			retire: func(t *testing.T, w *World, _ *componentStore[retainedPayload], _ []EntityID) {
				t.Helper()

				w.resetECS()
			},
		},
		{
			name: "restore empty",
			retire: func(t *testing.T, w *World, _ *componentStore[retainedPayload], _ []EntityID) {
				t.Helper()

				require.NoError(t, w.state.fromProto(&cardinalv1.WorldState{}))
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			w, payloads, ids, refs := newPayloadWorld(t)
			tt.retire(t, w, payloads, ids)
			assert.Zero(t, reachable(refs), "retired components stay reachable from the world")

			live := createWithNewPayload(t, w, payloads)
			assert.Equal(t, 1, reachable([]weak.Pointer[byte]{live}), "a live component is lost")
			require.NoError(t, w.state.checkWorld())
			runtime.KeepAlive(w)
			runtime.KeepAlive(payloads)
		})
	}
}

func runEmptyTick(ws *ecsState) {
	ws.beginTick()
	ws.endTick()
}

func allocatedSlabs[T any](s *componentStore[T]) int {
	n := 0

	for _, slab := range s.data.slabs {
		if slab != nil {
			n++
		}
	}

	return n
}

// spikeWorld creates peak entities holding ComponentA, then destroys all but the first kept.
func spikeWorld(t *testing.T, peak, kept int) (*World, *componentStore[testutils.ComponentA], []EntityID) {
	t.Helper()

	w := newBareWorld()
	compA, err := w.tryRegisterComponent[testutils.ComponentA]()
	require.NoError(t, err)

	ids := make([]EntityID, peak)
	for i := range ids {
		ids[i] = w.Create()
		_, err = compA.Set(ids[i], testutils.ComponentA{X: float64(i)})
		require.NoError(t, err)
	}

	for _, id := range ids[kept:] {
		require.True(t, w.Destroy(id))
	}

	return w, compA, ids
}

// TestWorld_ReleasesIdleSlabs pins the memory behavior after a spike: a slab is released once it
// has been empty at two consecutive sweeps, released slabs are collectable, refilling reallocates
// them, and the entity table keeps every index so stale EntityIDs stay rejected.
func TestWorld_ReleasesIdleSlabs(t *testing.T) {
	t.Parallel()

	const peak, kept, slabs = 10 * slabSize, 3, 10

	w, compA, ids := spikeWorld(t, peak, kept)
	w.state.sweepEvery = 2

	assert.Equal(t, slabs, allocatedSlabs(compA), "slabs released before any sweep")

	weakSlabs := make([]weak.Pointer[[slabSize]testutils.ComponentA], slabs)
	for i, slab := range compA.data.slabs {
		weakSlabs[i] = weak.Make(slab)
	}

	before, err := w.state.toProto()
	require.NoError(t, err)

	// Ticks 1 to 3 run one sweep, which only marks the empty slabs.
	for range 3 {
		runEmptyTick(w.state)
	}

	assert.Equal(t, slabs, allocatedSlabs(compA), "slabs released after a single sweep")

	runEmptyTick(w.state) // Second sweep.

	// Slab 0 holds the kept entities. Outside -tags release the quarantine ring still holds the
	// last 32 freed slots, which keeps the last slab.
	released := allocatedSlabs(compA)
	assert.LessOrEqual(t, released, 2, "empty slabs survived two sweeps")
	assert.NotNil(t, compA.data.slabs[0], "the slab holding live entities was released")
	assert.Less(t, len(compA.data.freeSlots), released*slabSize, "released slabs' slots stayed in the freelist")
	require.NoError(t, w.state.checkWorld())

	after, err := w.state.toProto()
	require.NoError(t, err)
	assert.True(t, proto.Equal(before, after), "releasing slabs changed the snapshot")

	runtime.GC()
	runtime.GC()

	collected := 0

	for _, ref := range weakSlabs {
		if ref.Value() == nil {
			collected++
		}
	}

	assert.Equal(t, slabs-released, collected, "released slabs are still reachable")

	for i, id := range ids[:kept] {
		got, ok := compA.Get(id)
		require.True(t, ok, "a live component was lost")
		assert.InDelta(t, float64(i), got.X, 0, "a live component changed")
	}

	// Refilling reuses the freed slots and reallocates their slabs.
	refill := make([]EntityID, 0, peak-kept)
	for i := range peak - kept {
		eid := w.Create()
		_, err = compA.Set(eid, testutils.ComponentA{X: float64(i)})
		require.NoError(t, err)

		refill = append(refill, eid)
	}

	assert.LessOrEqual(t, allocatedSlabs(compA), slabs+1, "refill grew past the peak")
	assert.Len(t, w.state.entities, peak, "refill grew the entity table")
	require.NoError(t, w.state.checkWorld())

	for i, id := range refill {
		got, ok := compA.Get(id)
		require.True(t, ok)
		assert.InDelta(t, float64(i), got.X, 0, "a refilled component was lost")
	}

	for _, id := range refill {
		require.True(t, w.Destroy(id))
	}

	// Restore rebuilds component storage for the live entities only.
	state, err := w.state.toProto()
	require.NoError(t, err)
	require.NoError(t, w.state.fromProto(state))

	assert.Len(t, compA.data.slabs, 1, "restore kept empty slabs")
	assert.Len(t, w.state.entities, peak, "restore dropped entity generations")
	assert.False(t, w.Alive(refill[0]), "a stale EntityID resolved after restore")
	require.NoError(t, w.state.checkWorld())
}

// TestWorld_WaveKeepsSlabs checks that a store refilled every tick keeps its slabs: waves of
// entities spawned and destroyed within each tick reuse the same slabs, even when every tick sweeps.
func TestWorld_WaveKeepsSlabs(t *testing.T) {
	t.Parallel()

	const wave = 3 * slabSize

	w := newBareWorld()
	compA, err := w.tryRegisterComponent[testutils.ComponentA]()
	require.NoError(t, err)

	w.state.sweepEvery = 1
	ids := make([]EntityID, wave)
	waveTick := func() {
		w.state.beginTick()

		for i := range ids {
			ids[i] = w.Create()
			_, err := compA.Set(ids[i], testutils.ComponentA{})
			require.NoError(t, err)
		}

		for _, id := range ids {
			require.True(t, w.Destroy(id))
		}

		w.state.endTick()
	}

	// Outside -tags release the second wave grows the store by the 32 slots the quarantine ring
	// holds back; later waves reuse the same slots.
	for range 4 {
		waveTick()
	}

	slabs := slices.Clone(compA.data.slabs)
	require.NotContains(t, slabs, (*[slabSize]testutils.ComponentA)(nil), "a slab was released")

	for i := range 50 {
		waveTick()
		require.True(t, slices.Equal(slabs, compA.data.slabs), "wave %d reallocated or released a slab", i)
	}

	require.NoError(t, w.state.checkWorld())
}
