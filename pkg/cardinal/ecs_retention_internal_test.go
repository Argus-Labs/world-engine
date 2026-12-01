package cardinal

import (
	"runtime"
	"strings"
	"testing"
	"unsafe"
	"weak"

	"github.com/argus-labs/world-engine/pkg/testutils"
	cardinalv1 "github.com/argus-labs/world-engine/proto/gen/go/worldengine/cardinal/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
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

// TestWorld_StorageKeepsHighWaterMarkUntilRestore pins the documented memory behavior: component
// slabs and the entity table stay at their peak size after entities are destroyed, freed slots are
// reused before new slabs are allocated, and a restore rebuilds component storage for the live
// entities only. The entity table keeps every index so stale EntityIDs stay rejected.
func TestWorld_StorageKeepsHighWaterMarkUntilRestore(t *testing.T) {
	t.Parallel()

	const peak, kept = 10 * slabSize, 3

	w := newBareWorld()
	compA, err := w.tryRegisterComponent[testutils.ComponentA]()
	require.NoError(t, err)

	ids := make([]EntityID, peak)
	for i := range ids {
		ids[i] = w.Create()
		_, err = compA.Set(ids[i], testutils.ComponentA{})
		require.NoError(t, err)
	}

	for _, id := range ids[kept:] {
		require.True(t, w.Destroy(id))
	}

	assert.Len(t, compA.data.slabs, peak/slabSize, "slabs shrank after destroy")
	assert.Len(t, w.state.entities, peak, "entity table shrank after destroy")

	// Refilling to the peak reuses freed slots rather than growing.
	refill := make([]EntityID, 0, peak-kept)
	for range peak - kept {
		eid := w.Create()
		_, err = compA.Set(eid, testutils.ComponentA{})
		require.NoError(t, err)

		refill = append(refill, eid)
	}

	// Outside -tags release the quarantine ring holds back up to half a slab of freed slots.
	assert.LessOrEqual(t, len(compA.data.slabs), peak/slabSize+1, "refill allocated new slabs")
	assert.Len(t, w.state.entities, peak, "refill grew the entity table")

	for _, id := range refill {
		require.True(t, w.Destroy(id))
	}

	state, err := w.state.toProto()
	require.NoError(t, err)
	require.NoError(t, w.state.fromProto(state))

	assert.Len(t, compA.data.slabs, 1, "restore kept empty slabs")
	assert.Len(t, w.state.entities, peak, "restore dropped entity generations")

	for _, id := range ids[:kept] {
		_, ok := compA.Get(id)
		assert.True(t, ok, "restore lost a live component")
	}

	assert.False(t, w.Alive(refill[0]), "a stale EntityID resolved after restore")
	require.NoError(t, w.state.checkWorld())
}
