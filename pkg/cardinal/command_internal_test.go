package cardinal

import (
	"context"
	"fmt"
	"math/rand/v2"
	"runtime"
	"sync"
	"testing"
	"weak"

	"github.com/argus-labs/world-engine/pkg/testutils"
	iscv1 "github.com/argus-labs/world-engine/proto/gen/go/worldengine/isc/v1"
	microv1 "github.com/argus-labs/world-engine/proto/gen/go/worldengine/micro/v1"
	"github.com/rotisserie/eris"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCommand_ModelFuzz(t *testing.T) {
	t.Parallel()
	prng := testutils.NewRand(t)

	const (
		opsMax    = 1 << 15
		opEnqueue = "enqueue"
		opDrain   = "drain"
		opGet     = "get"
	)

	impl := newCommandManager()
	model := newModelCommandManager()

	generators := make([]func() Named, 3)
	generators[0] = registerTestCommand[testutils.CommandA](t, prng, &impl, model)
	generators[1] = registerTestCommand[testutils.CommandB](t, prng, &impl, model)
	generators[2] = registerTestCommand[testutils.CommandC](t, prng, &impl, model)

	operations := []string{opEnqueue, opDrain, opGet}
	weights := testutils.RandOpWeights(prng, operations)

	for range opsMax {
		op := testutils.RandWeightedOp(prng, weights)
		switch op {
		case opEnqueue:
			payload := generators[prng.IntN(len(generators))]()
			pbPayload, err := serializeValue(payload)
			require.NoError(t, err)
			require.NotNil(t, pbPayload)

			sender := playerSender(testutils.RandString(prng, 8))
			if testutils.RandBool(prng) {
				sender = shardSender(&microv1.ServiceAddress{ServiceId: testutils.RandString(prng, 8)})
			}

			cmdpb := &iscv1.Command{
				Name:    payload.Name(),
				Address: &microv1.ServiceAddress{},
				Payload: pbPayload,
			}

			err = impl.enqueue(context.Background(), cmdpb, sender)
			require.NoError(t, err)

			model.enqueue(payload.Name(), commandRecord{
				name:    payload.Name(),
				address: &microv1.ServiceAddress{},
				sender:  sender,
				payload: payload,
			})

		case opDrain:
			modelAll := model.drain()
			implAll := impl.drain()

			assert.Len(t, implAll, len(modelAll), "drain count mismatch")
			assert.ElementsMatch(t, modelAll, implAll, "drain content mismatch")

			for _, gen := range generators {
				name := gen().Name()

				modelBuf, err := model.get(name)
				require.NoError(t, err)

				implBuf, err := impl.get(model.catalog[name])
				require.NoError(t, err)

				assert.Equal(t, modelBuf, implBuf, "buffer mismatch for command %q", name)
			}

		case opGet:
			name := generators[prng.IntN(len(generators))]().Name()

			modelBuf, err := model.get(name)
			require.NoError(t, err)

			implBuf, err := impl.get(model.catalog[name])
			require.NoError(t, err)

			assert.Equal(t, modelBuf, implBuf, "get mismatch for command %q", name)

		default:
			panic("unreachable")
		}
	}

	modelAll := model.drain()
	implAll := impl.drain()
	assert.Len(t, implAll, len(modelAll), "final drain count mismatch")
	assert.ElementsMatch(t, modelAll, implAll, "final drain content mismatch")

	for _, gen := range generators {
		name := gen().Name()

		modelBuf, err := model.get(name)
		require.NoError(t, err)

		implBuf, err := impl.get(model.catalog[name])
		require.NoError(t, err)

		assert.Equal(t, modelBuf, implBuf, "final buffer mismatch for command %q", name)
	}
}

func registerTestCommand[T Named](
	t *testing.T, prng *rand.Rand, impl *commandManager, model *modelCommandManager,
) func() Named {
	t.Helper()

	var zero T

	name := zero.Name()

	id, err := impl.register(name, newCommandQueue[T]())
	require.NoError(t, err)

	model.register(id, name)

	switch name {
	case testutils.CommandA{}.Name():
		return func() Named {
			return testutils.CommandA{X: prng.Float64(), Y: prng.Float64(), Z: prng.Float64()}
		}
	case testutils.CommandB{}.Name():
		return func() Named {
			return testutils.CommandB{
				ID:      uint64(prng.IntN(1 << 50)),
				Label:   testutils.RandString(prng, 10),
				Enabled: testutils.RandBool(prng),
			}
		}
	case testutils.CommandC{}.Name():
		return func() Named {
			return testutils.CommandC{Values: [8]int32{}, Counter: uint16(prng.Int())}
		}
	default:
		panic("unreachable")
	}
}

type modelCommandManager struct {
	catalog  map[string]commandID
	queued   map[string][]commandRecord
	commands map[string][]commandRecord
}

func newModelCommandManager() *modelCommandManager {
	return &modelCommandManager{
		catalog:  make(map[string]commandID),
		queued:   make(map[string][]commandRecord),
		commands: make(map[string][]commandRecord),
	}
}

func (m *modelCommandManager) register(id commandID, name string) {
	m.catalog[name] = id
	m.queued[name] = []commandRecord{}
	m.commands[name] = []commandRecord{}
}

func (m *modelCommandManager) enqueue(name string, cmd commandRecord) error {
	if _, exists := m.catalog[name]; !exists {
		return eris.Errorf("unregistered command: %s", name)
	}

	m.queued[name] = append(m.queued[name], cmd)

	return nil
}

func (m *modelCommandManager) get(name string) ([]commandRecord, error) {
	if _, exists := m.catalog[name]; !exists {
		return nil, eris.Errorf("unregistered command: %s", name)
	}

	return m.commands[name], nil
}

func (m *modelCommandManager) drain() []commandRecord {
	for name := range m.commands {
		m.commands[name] = m.queued[name]
		m.queued[name] = []commandRecord{}
	}

	var all []commandRecord
	for _, cmds := range m.commands {
		all = append(all, cmds...)
	}

	return all
}

func TestCommand_RegisterModelFuzz(t *testing.T) {
	t.Parallel()
	prng := testutils.NewRand(t)

	const opsMax = 1 << 15

	impl := newCommandManager()
	model := make(map[string]commandID)
	queue := newCommandQueue[testutils.SimpleCommand]()

	for range opsMax {
		name := testutils.RandString(prng, 50)
		implID, err := impl.register(name, queue)
		require.NoError(t, err)

		if modelID, exists := model[name]; exists {
			assert.Equal(t, modelID, implID, "ID mismatch for re-registered %q", name)
		} else {
			model[name] = implID
		}
	}

	seenIDs := make(map[commandID]string)
	for name, id := range model {
		if prevName, seen := seenIDs[id]; seen {
			t.Errorf("ID %d is mapped by both %q and %q", id, prevName, name)
		}

		seenIDs[id] = name
	}

	for name, id := range model {
		assert.Less(t, id, commandID(len(model)), "ID for %q is out of range", name)
	}

	for name, id := range model {
		buf, err := impl.get(id)
		require.NoError(t, err, "Get failed for command %q with ID %d", name, id)
		assert.Empty(t, buf, "buffer should be empty for %q", name)
	}
}

func TestCommand_NamesSorted(t *testing.T) {
	t.Parallel()

	m := newCommandManager()

	queue := newCommandQueue[testutils.SimpleCommand]()
	for _, name := range []string{"c", "a", "b"} {
		_, err := m.register(name, queue)
		require.NoError(t, err)
	}

	assert.Equal(t, []string{"a", "b", "c"}, m.names())
}

type impostorCommand struct{ Value int }

func (impostorCommand) Name() string { return testutils.SimpleCommand{}.Name() }

func TestCommand_RegisterRejectsNameCollision(t *testing.T) {
	t.Parallel()

	m := newCommandManager()
	name := testutils.SimpleCommand{}.Name()
	id, err := m.register(name, newCommandQueue[testutils.SimpleCommand]())
	require.NoError(t, err)

	again, err := m.register(name, newCommandQueue[testutils.SimpleCommand]())
	require.NoError(t, err)
	assert.Equal(t, id, again, "registering the same type again returns its ID")

	_, err = m.register(name, newCommandQueue[impostorCommand]())
	require.ErrorContains(t, err, "command simple_command already registered with a different type")
	assert.Equal(t, testutils.SimpleCommand{}, m.zero(name), "the name keeps its registered type")
}

func TestCommand_ConcurrentEnqueue(t *testing.T) {
	t.Parallel()

	const (
		numGoroutines      = 10
		commandsPerRoutine = 1000
	)

	impl := newCommandManager()

	_, err := impl.register(testutils.CommandA{}.Name(), newCommandQueue[testutils.CommandA]())
	require.NoError(t, err)
	_, err = impl.register(testutils.CommandB{}.Name(), newCommandQueue[testutils.CommandB]())
	require.NoError(t, err)

	var (
		wg sync.WaitGroup
		mu sync.Mutex
	)

	start := make(chan struct{})
	expected := make([]commandRecord, 0, numGoroutines*commandsPerRoutine)

	for range numGoroutines {
		wg.Go(func() {
			prng := testutils.NewRand(t)

			<-start

			for i := range commandsPerRoutine {
				var payload Named
				if testutils.RandBool(prng) {
					payload = testutils.CommandA{X: float64(i), Y: prng.Float64(), Z: 0}
				} else {
					payload = testutils.CommandB{ID: uint64(i), Label: "test", Enabled: true}
				}

				pbPayload, err := serializeValue(payload)
				if err != nil {
					t.Errorf("Serialize failed: %v", err)
					return
				}

				cmdpb := &iscv1.Command{
					Name:    payload.Name(),
					Address: &microv1.ServiceAddress{},
					Payload: pbPayload,
				}

				if err := impl.enqueue(context.Background(), cmdpb, playerSender("test-player")); err != nil {
					t.Errorf("Enqueue failed: %v", err)
					return
				}

				mu.Lock()

				expected = append(expected, commandRecord{
					name:    payload.Name(),
					address: &microv1.ServiceAddress{},
					sender:  playerSender("test-player"),
					payload: payload,
				})
				mu.Unlock()
			}
		})
	}

	close(start)
	wg.Wait()

	all := impl.drain()
	expectedTotal := numGoroutines * commandsPerRoutine
	assert.Len(t, all, expectedTotal, "total command count mismatch")
	assert.ElementsMatch(t, expected, all, "command content mismatch")
}

type retentionCommand struct{ Data []byte }

func (retentionCommand) Name() string { return "retention_command" }

func TestCommand_RetiredPayloadsAreCollectable(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name   string
		retire func(*commandManager)
	}{
		{name: "next drain", retire: func(m *commandManager) { m.drain() }},
		{name: "clear", retire: func(m *commandManager) { m.clear() }},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			m, refs := drainRetentionCommands(t, tc.retire)
			assert.Equal(t, 0, countLiveWeakRefs(refs), "manager retains retired command payloads")
			runtime.KeepAlive(m)
			assert.Equal(t, 0, countLiveWeakRefs(refs), "payloads retained outside the manager")
		})
	}
}

//go:noinline
func drainRetentionCommands(
	t *testing.T, retire func(*commandManager),
) (*commandManager, []weak.Pointer[byte]) {
	t.Helper()

	const n = 16

	m := newCommandManager()
	id, err := m.register(retentionCommand{}.Name(), newCommandQueue[retentionCommand]())
	require.NoError(t, err)

	for range n {
		payload, err := serializeValue(retentionCommand{Data: make([]byte, 4<<10)})
		require.NoError(t, err)

		err = m.enqueue(t.Context(), &iscv1.Command{
			Name:    retentionCommand{}.Name(),
			Address: &microv1.ServiceAddress{},
			Payload: payload,
		}, playerSender("player"))
		require.NoError(t, err)
	}

	require.Len(t, m.drain(), n)

	commands, err := m.get(id)
	require.NoError(t, err)

	refs := make([]weak.Pointer[byte], 0, n)

	for _, cmd := range commands {
		payload, ok := cmd.payload.(retentionCommand)
		require.True(t, ok)

		refs = append(refs, weak.Make(&payload.Data[0]))
	}

	retire(&m)

	return &m, refs
}

func TestQueue_ModelFuzz(t *testing.T) {
	t.Parallel()
	prng := testutils.NewRand(t)

	const (
		opsMax    = 1 << 15
		opEnqueue = "enqueue"
		opDrain   = "drain"
	)

	operations := []string{opEnqueue, opDrain}
	weights := testutils.RandOpWeights(prng, operations)

	impl := newCommandQueue[testutils.SimpleCommand]()
	model := make([]commandRecord, 0)

	for range opsMax {
		op := testutils.RandWeightedOp(prng, weights)
		switch op {
		case opEnqueue:
			cmd := testutils.SimpleCommand{Value: int(prng.Int32())}
			payload := cmd.MarshalWire()
			name := cmd.Name()

			corruptName := prng.IntN(10) == 1
			if corruptName {
				name = "wrong-name"
			}

			sender := playerSender("value doesn't matter")

			cmdpb := &iscv1.Command{
				Name:    name,
				Address: &microv1.ServiceAddress{},
				Payload: payload,
			}

			sizeBefore := impl.len()
			err := impl.enqueue(context.Background(), cmdpb, sender)

			if corruptName {
				require.Error(t, err, "enqueue should fail for mismatched command name")
				assert.Equal(t, sizeBefore, impl.len(), "queue size should not change on error")
			} else {
				require.NoError(t, err, "enqueue should succeed for valid command")

				model = append(model, commandRecord{
					name:    name,
					address: &microv1.ServiceAddress{},
					sender:  sender,
					payload: cmd,
				})
			}

		case opDrain:
			var implResult []commandRecord
			impl.drain(&implResult)

			assert.Len(t, implResult, len(model), "drain count mismatch")

			for i := range implResult {
				assert.Equal(t, model[i], implResult[i], "command[%d] mismatch", i)
			}

			assert.Zero(t, impl.len(), "queue should be empty after drain")

			var secondDrain []commandRecord
			impl.drain(&secondDrain)
			assert.Empty(t, secondDrain, "second drain should yield no new commands")

			model = model[:0]

		default:
			panic("unreachable")
		}
	}

	var finalResult []commandRecord
	impl.drain(&finalResult)
	assert.Len(t, finalResult, len(model), "final drain count mismatch")

	for i := range finalResult {
		assert.Equal(t, model[i], finalResult[i], "final command[%d] mismatch", i)
	}
}

func assertCodecRoundTripType[T Named](t *testing.T, value T) {
	t.Helper()

	payload, err := serializeValue(value)
	require.NoError(t, err)

	q := newCommandQueue[T]()
	require.NoError(t, q.enqueue(context.Background(), &iscv1.Command{
		Name:    value.Name(),
		Address: &microv1.ServiceAddress{},
		Payload: payload,
	}, playerSender("round-trip")))

	var drained []commandRecord
	q.drain(&drained)
	require.Len(t, drained, 1)

	got, ok := drained[0].payload.(T)
	require.Truef(t, ok, "payload type identity lost: got %T, want %T", drained[0].payload, value)
	assert.Equal(t, value, got)
}

func TestQueue_CodecRoundTripPreservesType(t *testing.T) {
	t.Parallel()

	assertCodecRoundTripType(t, testutils.SimpleCommand{Value: 42})
	assertCodecRoundTripType(t, testutils.CommandA{X: 1.5, Y: -2.25, Z: 3.75})
	assertCodecRoundTripType(t, testutils.CommandB{ID: 7, Label: "hello world", Enabled: true})
	assertCodecRoundTripType(t, testutils.CommandC{Values: [8]int32{1, 2, 3, 4, 5, 6, 7, 8}, Counter: 9})
	assertCodecRoundTripType(t, plainCommand{ID: 9007199254740993, Values: []int{-7, 31}})
}

type plainCommand struct {
	ID     uint64
	Values []int
}

func (plainCommand) Name() string { return "plain" }

func TestQueueRejectsMalformedPayload(t *testing.T) {
	t.Parallel()

	q := newCommandQueue[plainCommand]()
	err := q.enqueue(context.Background(), &iscv1.Command{
		Name:    "plain",
		Payload: []byte{0x81, 0xa6, 'V', 'a', 'l', 'u', 'e', 's', 0xc4, 0x01, 'x'},
	}, playerSender("player"))
	require.ErrorContains(t, err, "failed to decode command payload")
	require.Zero(t, q.len())
}

func TestSender(t *testing.T) {
	t.Parallel()

	player := playerSender("alice")
	id, ok := player.player()
	assert.Equal(t, "alice", id)
	assert.True(t, ok)
	_, ok = player.otherWorld()
	assert.False(t, ok)
	assert.Equal(t, "alice", player.id)

	shard := shardSender(&microv1.ServiceAddress{
		Project:   "proj",
		ServiceId: "lobby",
	})
	from, ok := shard.otherWorld()
	assert.Equal(t, OtherWorld{Project: "proj", ShardID: "lobby"}, from)
	assert.True(t, ok)
	_, ok = shard.player()
	assert.False(t, ok)
	assert.Equal(t, "proj.lobby", shard.id)

	_, ok = commandSender{}.player()
	assert.False(t, ok, "a zero sender is not a player")
}

// A drain takes one cut across every queue: a command enqueued after another command returned from
// enqueue is never drained in an earlier tick, even when it is of a different type.
func TestCommand_DrainIsOneCutAcrossQueues(t *testing.T) {
	t.Parallel()

	const (
		fillers = 256 // Queues drained between A's and B's, to widen the window a split cut needs
		sends   = 20000
	)

	m := newCommandManager()

	_, err := m.register(testutils.CommandA{}.Name(), newCommandQueue[testutils.CommandA]())
	require.NoError(t, err)

	for i := range fillers {
		name := fmt.Sprintf("filler_%d", i)
		_, err = m.register(name, newTypedCommandQueue[testutils.CommandA](name))
		require.NoError(t, err)
	}

	_, err = m.register(testutils.CommandB{}.Name(), newCommandQueue[testutils.CommandB]())
	require.NoError(t, err)

	enqueue := func(payload Named) {
		data, err := serializeValue(payload)
		if err != nil {
			t.Errorf("serialize: %v", err)
			return
		}

		cmd := &iscv1.Command{Name: payload.Name(), Address: &microv1.ServiceAddress{}, Payload: data}
		if err := m.enqueue(context.Background(), cmd, playerSender("p")); err != nil {
			t.Errorf("enqueue: %v", err)
		}
	}

	done := make(chan struct{})

	go func() {
		defer close(done)

		for i := range sends {
			enqueue(testutils.CommandA{X: float64(i)})
			enqueue(testutils.CommandB{ID: uint64(i)})
		}
	}()

	tickOfA := make(map[int]int, sends)
	tickOfB := make(map[int]int, sends)

	for tick := 0; ; tick++ {
		finished := false

		select {
		case <-done:
			finished = true
		default:
		}

		for _, rec := range m.drain() {
			switch p := rec.payload.(type) {
			case testutils.CommandA:
				tickOfA[int(p.X)] = tick
			case testutils.CommandB:
				tickOfB[int(p.ID)] = tick
			}
		}

		if finished {
			break
		}
	}

	require.Len(t, tickOfA, sends)
	require.Len(t, tickOfB, sends)

	for i := range sends {
		if tickOfB[i] < tickOfA[i] {
			t.Fatalf("B#%d (sent after A#%d returned) drained in tick %d, before A#%d in tick %d",
				i, i, tickOfB[i], i, tickOfA[i])
		}
	}
}
