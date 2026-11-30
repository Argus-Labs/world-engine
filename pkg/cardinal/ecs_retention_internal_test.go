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
