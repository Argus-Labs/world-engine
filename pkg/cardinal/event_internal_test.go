package cardinal

import (
	"context"
	"runtime"
	"strconv"
	"testing"
	"weak"

	"github.com/argus-labs/world-engine/pkg/testutils"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestEvent_ModelFuzz(t *testing.T) {
	t.Parallel()
	prng := testutils.NewRand(t)

	const (
		opsMax     = 1 << 15 // 32_768 iterations
		opEnqueue  = "enqueue"
		opDispatch = "dispatch"
	)

	impl := newEventManager(16) // Small, so the fuzz also grows the buffer.
	model := make([]eventRecord, 0)
	dispatched := make([]eventRecord, 0)

	kinds := []eventKind{eventKindDefault, eventKindInterShardCommand}
	for _, kind := range kinds {
		impl.registerHandler(kind, func(_ context.Context, e eventRecord) error {
			dispatched = append(dispatched, e)
			return nil
		})
	}

	operations := []string{opEnqueue, opDispatch}
	weights := testutils.RandOpWeights(prng, operations)

	for range opsMax {
		op := testutils.RandWeightedOp(prng, weights)
		switch op {
		case opEnqueue:
			kind := kinds[prng.IntN(len(kinds))]
			e := eventRecord{kind: kind, payload: encodedEventPayload{name: strconv.Itoa(prng.Int())}}

			impl.enqueue(e)
			model = append(model, e)

		case opDispatch:
			err := impl.dispatch(context.Background())
			require.NoError(t, err)

			assert.Equal(t, model, dispatched, "events must dispatch in emission order")

			model = model[:0]
			dispatched = dispatched[:0]

		default:
			panic("unreachable")
		}
	}

	err := impl.dispatch(context.Background())
	require.NoError(t, err)
	assert.Equal(t, model, dispatched, "final dispatched events mismatch")
}

func TestEvent_RetiredPayloadsAreCollectable(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name   string
		retire func(*testing.T, *eventManager)
	}{
		{name: "dispatch", retire: func(t *testing.T, m *eventManager) {
			require.NoError(t, m.dispatch(t.Context()))
		}},
		{name: "clear", retire: func(_ *testing.T, m *eventManager) { m.clear() }},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			m, refs := retireRetentionEvents(t, tc.retire)
			assert.Equal(t, 0, countLiveWeakRefs(refs), "manager retains retired event payloads")
			runtime.KeepAlive(m)
			assert.Equal(t, 0, countLiveWeakRefs(refs), "payloads retained outside the manager")
		})
	}
}

//go:noinline
func retireRetentionEvents(
	t *testing.T, retire func(*testing.T, *eventManager),
) (*eventManager, []weak.Pointer[byte]) {
	t.Helper()

	const (
		capacity = 4
		n        = capacity * 4
	)

	m := newEventManager(capacity)
	m.registerHandler(eventKindDefault, func(context.Context, eventRecord) error { return nil })

	refs := make([]weak.Pointer[byte], 0, n)
	for range n {
		payload := make([]byte, 4<<10)
		refs = append(refs, weak.Make(&payload[0]))
		m.enqueue(eventRecord{kind: eventKindDefault, payload: encodedEventPayload{name: "retained", data: payload}})
	}

	retire(t, &m)

	return &m, refs
}

func countLiveWeakRefs(refs []weak.Pointer[byte]) int {
	runtime.GC()

	live := 0

	for _, ref := range refs {
		if ref.Value() != nil {
			live++
		}
	}

	return live
}
