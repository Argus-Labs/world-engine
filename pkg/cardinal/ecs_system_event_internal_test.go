package cardinal

import (
	"runtime"
	"strconv"
	"testing"
	"weak"

	"github.com/argus-labs/world-engine/pkg/testutils"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSystemEvent_ModelFuzz(t *testing.T) {
	t.Parallel()
	prng := testutils.NewRand(t)

	const (
		opsMax            = 1 << 15
		opEnqueue         = "enqueue"
		opGet             = "get"
		opClear           = "clear"
		nSystemEventTypes = 128
	)

	operations := []string{opEnqueue, opGet, opClear}
	weights := testutils.RandOpWeights(prng, operations)

	impl := newSystemEventManager()
	queues := make(map[string]*systemEventQueue[modelFuzzSystemEvent], nSystemEventTypes)
	model := make(map[string][]modelFuzzSystemEvent, nSystemEventTypes)

	for id := range nSystemEventTypes {
		name := seidToString(systemEventID(id))
		q, _, err := impl.register[modelFuzzSystemEvent](name)
		require.NoError(t, err)

		queues[name] = q
		model[name] = []modelFuzzSystemEvent{}
	}

	for range opsMax {
		switch testutils.RandWeightedOp(prng, weights) {
		case opEnqueue:
			name := testutils.RandMapKey(prng, model)
			systemEvent := modelFuzzSystemEvent{
				EventName: name,
				Counter:   prng.Uint64(),
				Enabled:   prng.Float64() < 0.5,
			}

			queues[name].Emit(systemEvent)
			model[name] = append(model[name], systemEvent)

		case opGet:
			name := testutils.RandMapKey(prng, model)
			implSysEvents := queues[name].Events()
			modelSysEvents := model[name]

			assert.Len(t, implSysEvents, len(modelSysEvents), "get(%s) length mismatch", name)

			for i := range modelSysEvents {
				assert.Equal(t, modelSysEvents[i], implSysEvents[i], "get(%s)[%d] mismatch", name, i)
			}

		case opClear:
			impl.clear()

			for name := range model {
				model[name] = []modelFuzzSystemEvent{}
				assert.Empty(t, queues[name].Events(), "clear() should empty buffer for %s", name)
			}

		default:
			panic("unreachable")
		}
	}

	assert.Len(t, impl.catalog, len(model), "catalog length mismatch")

	for name, modelEvents := range model {
		implEvents := queues[name].Events()
		assert.Len(t, implEvents, len(modelEvents), "final state: %s length mismatch", name)

		for i := range modelEvents {
			assert.Equal(t, modelEvents[i], implEvents[i], "final state: %s[%d] mismatch", name, i)
		}
	}
}

type modelFuzzSystemEvent struct {
	EventName string
	Counter   uint64
	Enabled   bool
}

func (s modelFuzzSystemEvent) Name() string { return s.EventName }

func TestSystemEvent_RegisterModelFuzz(t *testing.T) {
	t.Parallel()
	prng := testutils.NewRand(t)

	const opsMax = 1 << 15

	impl := newSystemEventManager()
	model := make(map[string]systemEventID)

	for range opsMax {
		nameID := systemEventID(prng.IntN(opsMax / 4))
		name := seidToString(nameID)
		_, implID, err := impl.register[modelFuzzSystemEvent](name)
		require.NoError(t, err)

		if modelID, exists := model[name]; exists {
			assert.Equal(t, modelID, implID, "ID mismatch for re-registered %q", name)
		} else {
			model[name] = implID
		}
	}

	seenIDs := make(map[systemEventID]string)
	for name, id := range impl.catalog {
		if prevName, seen := seenIDs[id]; seen {
			t.Errorf("ID %d is mapped by both %q and %q", id, prevName, name)
		}

		seenIDs[id] = name
		assert.Less(t, id, impl.nextID, "ID for %q is out of range", name)
	}

	assert.Len(t, impl.catalog, len(model), "catalog length mismatch")

	for name, modelID := range model {
		implID, exists := impl.catalog[name]
		require.True(t, exists, "system event %q should be registered", name)
		assert.Equal(t, modelID, implID, "ID mismatch for %q", name)
	}
}

func seidToString(id systemEventID) string {
	return strconv.FormatUint(uint64(id), 10)
}

func TestSystemEvent_TypedRegistrationPreservesQueue(t *testing.T) {
	t.Parallel()

	s := newSystemEventManager()

	_, _, err := s.register[modelFuzzSystemEvent]("")
	require.ErrorContains(t, err, "system event name cannot be empty")
	_, err = s.lookup[modelFuzzSystemEvent]("missing")
	require.ErrorIs(t, err, errSystemEventNotFound)

	q1, id, err := s.register[modelFuzzSystemEvent]("first")
	require.NoError(t, err)
	require.Equal(t, systemEventID(0), id)
	q1.Emit(modelFuzzSystemEvent{EventName: "first", Counter: 42, Enabled: true})

	q1Dup, dupID, err := s.register[modelFuzzSystemEvent]("first")
	require.NoError(t, err)
	require.Equal(t, systemEventID(0), dupID)
	require.Same(t, q1, q1Dup)

	q2, secondID, err := s.register[modelFuzzSystemEvent]("second")
	require.NoError(t, err)
	require.Equal(t, systemEventID(1), secondID)

	assert.Equal(t, []modelFuzzSystemEvent{{EventName: "first", Counter: 42, Enabled: true}}, q1.Events())
	assert.Empty(t, q2.Events())

	s.clear()
	assert.Empty(t, q1.Events())
	q1.Emit(modelFuzzSystemEvent{EventName: "first", Counter: 7})
	assert.Equal(t, []modelFuzzSystemEvent{{EventName: "first", Counter: 7}}, q1.Events())
}

type conflictingSystemEvent struct {
	testutils.SimpleSystemEvent
}

func TestWorld_RegisterSystemEventRejectsNameCollision(t *testing.T) {
	t.Parallel()

	w := newBareWorld()
	q, err := w.tryRegisterSystemEvent[testutils.SimpleSystemEvent]()
	require.NoError(t, err)
	q.Emit(testutils.SimpleSystemEvent{Value: 42})

	qDup, err := w.tryRegisterSystemEvent[testutils.SimpleSystemEvent]()
	require.NoError(t, err)
	require.Same(t, q, qDup)

	_, err = w.tryRegisterSystemEvent[conflictingSystemEvent]()
	require.ErrorContains(t, err, "system event simple_system_event already registered with a different type")

	require.Equal(t, []testutils.SimpleSystemEvent{{Value: 42}}, q.Events())
	q.Emit(testutils.SimpleSystemEvent{Value: 7})
	require.Equal(t, []testutils.SimpleSystemEvent{{Value: 42}, {Value: 7}}, q.Events())
}

type retentionSystemEvent struct{ Data []byte }

func (retentionSystemEvent) Name() string { return "retention_system_event" }

func TestSystemEvent_ClearedEventsAreCollectable(t *testing.T) {
	t.Parallel()

	s, refs := clearRetentionSystemEvents(t)
	assert.Equal(t, 0, liveRefs(refs), "manager retains cleared system events")
	runtime.KeepAlive(s)
	assert.Equal(t, 0, liveRefs(refs), "system events retained outside the manager")
}

//go:noinline
func clearRetentionSystemEvents(t *testing.T) (*systemEventManager, []weak.Pointer[byte]) {
	t.Helper()

	const n = 16

	s := newSystemEventManager()
	q, _, err := s.register[retentionSystemEvent](retentionSystemEvent{}.Name())
	require.NoError(t, err)

	refs := make([]weak.Pointer[byte], 0, n)
	for range n {
		data := make([]byte, 4<<10)
		refs = append(refs, weak.Make(&data[0]))
		q.Emit(retentionSystemEvent{Data: data})
	}

	s.clear()

	return &s, refs
}

func liveRefs(refs []weak.Pointer[byte]) int {
	runtime.GC()

	live := 0

	for _, ref := range refs {
		if ref.Value() != nil {
			live++
		}
	}

	return live
}
