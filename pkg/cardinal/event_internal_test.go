package cardinal

import (
	"context"
	"runtime"
	"strconv"
	"sync"
	"testing"
	"testing/synctest"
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

	impl := newEventManager(1024)
	model := make([]eventRecord, 0)

	var (
		dispatched []eventRecord
		mu         sync.Mutex
	)

	numKinds := prng.IntN(256) + 1
	for i := range numKinds {
		impl.registerHandler(eventKind(i), func(_ context.Context, e eventRecord) error {
			mu.Lock()

			dispatched = append(dispatched, e)
			mu.Unlock()

			return nil
		})
	}

	operations := []string{opEnqueue, opDispatch}
	weights := testutils.RandOpWeights(prng, operations)

	for range opsMax {
		op := testutils.RandWeightedOp(prng, weights)
		switch op {
		case opEnqueue:
			kind := eventKind(prng.IntN(numKinds))
			e := eventRecord{kind: kind, payload: encodedEventPayload{name: strconv.Itoa(prng.Int())}}

			impl.enqueue(e)
			model = append(model, e)

		case opDispatch:
			err := impl.dispatch(context.Background())
			require.NoError(t, err)

			assert.ElementsMatch(t, model, dispatched, "dispatched events mismatch")

			model = model[:0]
			dispatched = dispatched[:0]

		default:
			panic("unreachable")
		}
	}

	err := impl.dispatch(context.Background())
	require.NoError(t, err)
	assert.ElementsMatch(t, model, dispatched, "final dispatched events mismatch")
}

func TestEvent_EnqueueChannelFull(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		const (
			channelCapacity = 16
			totalEvents     = channelCapacity * 3
		)

		impl := newEventManager(channelCapacity)

		var dispatched []eventRecord

		impl.registerHandler(eventKindDefault, func(_ context.Context, e eventRecord) error {
			dispatched = append(dispatched, e)
			return nil
		})

		done := false

		go func() {
			for i := range totalEvents {
				impl.enqueue(eventRecord{kind: eventKindDefault, payload: encodedEventPayload{name: strconv.Itoa(i)}})
			}

			done = true
		}()

		synctest.Wait()

		if !done {
			t.Fatal("enqueue blocked: channel overflow not handled")
		}

		err := impl.dispatch(context.Background())
		require.NoError(t, err)
		assert.Len(t, dispatched, totalEvents, "expected all %d events to be captured", totalEvents)

		for i, evt := range dispatched {
			assert.Equal(t, eventKindDefault, evt.kind, "event kind mismatch at index %d", i)
			assert.Equal(t, strconv.Itoa(i), evt.payload.name, "payload mismatch at index %d", i)
		}
	})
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
		channelCapacity = 4
		n               = channelCapacity * 4
	)

	m := newEventManager(channelCapacity)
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
