package cardinal

import (
	"context"
	"fmt"
	"slices"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/argus-labs/world-engine/pkg/cardinal/snapshot"
	cardinalv1 "github.com/argus-labs/world-engine/proto/gen/go/worldengine/cardinal/v1"
	iscv1 "github.com/argus-labs/world-engine/proto/gen/go/worldengine/isc/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type snapshotBalance struct{ Coins int }

func (snapshotBalance) Name() string { return "snapshot_balance" }

func TestRunLoopPanicPreservesCompletedSnapshot(t *testing.T) {
	for _, async := range []bool{false, true} {
		t.Run(fmt.Sprintf("async=%t", async), func(t *testing.T) {
			w := newTestWorld(t)
			if async {
				w.snapshotWriter.Stop(context.Background())

				w.snapshotWriter = snapshot.NewAsyncWriter(w.snapshotStorage, &w.tel)
				defer w.snapshotWriter.Stop(context.Background())
			}

			w.options.TickRate = 1000
			balances := w.RegisterComponent[snapshotBalance]()

			var sender, recipient EntityID

			w.AddSystem(func(w *World) {
				if w.TickHeight() == 0 {
					sender = w.Create()
					balances.Set(sender, snapshotBalance{Coins: 100})

					recipient = w.Create()
					balances.Set(recipient, snapshotBalance{})

					return
				}

				balances.MustGet(sender).Coins = 90

				panic("transfer interrupted before recipient credit")
			})

			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()

			require.PanicsWithValue(t, "transfer interrupted before recipient credit", func() {
				_ = w.run(ctx)
			})
			require.NoError(t, w.snapshotWriter.Drain(ctx))

			// Restart from the actual stored bytes, not the partially mutated live world.
			restored := newTestWorld(t)
			restoredBalances := restored.RegisterComponent[snapshotBalance]()
			restored.useSyncSnapshotStorage(w.snapshotStorage)
			restored.init()
			require.NoError(t, restored.restore(ctx))
			assert.Equal(t, uint64(1), restored.TickHeight())
			assert.Equal(t, 100, restoredBalances.MustGet(sender).Coins)
			assert.Equal(t, 0, restoredBalances.MustGet(recipient).Coins)
		})
	}
}

func TestRunLoopShutdownPersistsUnsnapshottedTick(t *testing.T) {
	for _, async := range []bool{false, true} {
		t.Run(fmt.Sprintf("async=%t", async), func(t *testing.T) {
			w := newTestWorld(t)
			if async {
				w.snapshotWriter.Stop(context.Background())

				w.snapshotWriter = snapshot.NewAsyncWriter(w.snapshotStorage, &w.tel)
				defer w.snapshotWriter.Stop(context.Background())
			}

			w.options.SnapshotRate = 100
			balances := w.RegisterComponent[snapshotBalance]()

			var account EntityID

			w.AddSystem(func(w *World) {
				if w.TickHeight() == 0 {
					account = w.Create()
				}

				balances.Set(account, snapshotBalance{Coins: 100 + int(w.TickHeight())})
			})

			// Only tick 0 is a scheduled snapshot; shutdown must also save completed tick 2.
			runSnapshotTicks(t, w, 3)

			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()

			require.NoError(t, w.snapshotWriter.Drain(ctx))

			restored := newTestWorld(t)
			restoredBalances := restored.RegisterComponent[snapshotBalance]()
			restored.useSyncSnapshotStorage(w.snapshotStorage)
			restored.init()
			require.NoError(t, restored.restore(ctx))
			assert.Equal(t, uint64(3), restored.TickHeight())
			assert.Equal(t, 102, restoredBalances.MustGet(account).Coins)
		})
	}
}

// newTestWorld builds a minimal, isolated World backed by the in-memory snapshot storage and a
// synchronous writer. Debug stepping lets tests drive shutdown at an exact tick height.
func newTestWorld(t *testing.T) *World {
	t.Helper()
	t.Setenv("LOG_LEVEL", "disabled")

	debug := true
	w, err := NewWorld(WorldOptions{
		Project:             "bug-repro",
		ShardID:             "0",
		TickRate:            1,
		SnapshotStorageType: snapshot.StorageTypeNop,
		SnapshotRate:        1,
		Debug:               &debug,
	})
	require.NoError(t, err)

	// Swap the nop storage for one that keeps the last snapshot and validates its envelope, and
	// write to it synchronously so the test observes every Write immediately.
	w.useSyncSnapshotStorage(&memSnapshotStorage{t: t})

	return w
}

// runSnapshotTicks runs a fixed number of ticks, then exercises run's normal shutdown.
func runSnapshotTicks(t *testing.T, w *World, ticks int) {
	t.Helper()
	w.debug.setPaused(true)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	runErr := make(chan error, 1)
	go func() { runErr <- w.run(ctx) }()

	for range ticks {
		reply := make(chan uint64, 1)
		select {
		case w.debug.control.stepCh <- reply:
			<-reply
		case err := <-runErr:
			t.Fatalf("run stopped before stepping: %v", err)
		}
	}

	cancel()
	require.ErrorIs(t, <-runErr, context.Canceled)
}

// stepRunLoop drives w's real run loop: it pauses the loop, steps it n times, checking each reported
// height, then shuts it down cleanly so the loop writes its final snapshot. It returns the height
// the pause reported, which is the height run restored.
func stepRunLoop(t *testing.T, w *World, n int) uint64 {
	t.Helper()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	runErr := make(chan error, 1)
	go func() { runErr <- w.run(ctx) }()

	pauseReply := make(chan uint64, 1)
	select {
	case w.debug.control.pauseCh <- pauseReply:
	case err := <-runErr:
		t.Fatalf("run stopped before pausing: %v", err)
	}

	paused := <-pauseReply

	for i := range n {
		stepReply := make(chan uint64, 1)
		w.debug.control.stepCh <- stepReply

		require.Equal(t, paused+uint64(i+1), <-stepReply, "step %d", i+1)
	}

	cancel()
	require.ErrorIs(t, <-runErr, context.Canceled, "run should return context.Canceled on shutdown")

	return paused
}

// TestRestartPreservesTickHeight runs N ticks through the real run loop and a clean shutdown, then
// restarts the world on the same storage several times without ticking. The final snapshot must
// carry the pre-increment label N-1, matching persistState so restore's +1 is right, and a world
// that never ticked must write none. Every restart, and a fresh World with debug off, must resume at
// N. Before the fix the final snapshot used the post-increment label, so the height crept up by one
// per restart.
func TestRestartPreservesTickHeight(t *testing.T) {
	for _, ticks := range []int{0, 3, 5} {
		t.Run(fmt.Sprintf("%d ticks", ticks), func(t *testing.T) {
			want := uint64(ticks)

			w := newTestWorld(t)
			storage := w.snapshotStorage
			require.Zero(t, stepRunLoop(t, w, ticks), "pause should report the pre-tick height 0")

			data, err := storage.Load(context.Background())
			if ticks == 0 {
				require.ErrorIs(
					t,
					err,
					snapshot.ErrSnapshotNotFound,
					"a world that never ticked must not write a final snapshot",
				)
			} else {
				require.NoError(t, err)
				snap, err := snapshot.Decode(data)
				require.NoError(t, err)
				assert.Equal(t, want-1, snap.GetTickHeight(), "the final snapshot must use the pre-increment label")
			}

			for restart := range 4 {
				w = newTestWorld(t)
				w.useSyncSnapshotStorage(storage)
				require.Equal(t, want, stepRunLoop(t, w, 0), "run restored the wrong height on restart %d", restart+1)
				require.NoError(t, w.restore(context.Background()))
				require.Equal(t, want, w.currentTick.height, "height drifted on restart %d", restart+1)
			}

			debugOff := false
			fresh, err := NewWorld(WorldOptions{
				Project: "bug-repro", ShardID: "0",
				TickRate: 1, SnapshotStorageType: snapshot.StorageTypeNop, SnapshotRate: 1, Debug: &debugOff,
			})
			require.NoError(t, err)
			fresh.useSyncSnapshotStorage(storage)
			fresh.initECS()
			require.NoError(t, fresh.restore(context.Background()))
			assert.Equal(t, want, fresh.currentTick.height, "a fresh World restored the wrong height")
		})
	}
}

// TestCrashMidTickRestoresCorrectly simulates a crash after persistState ran (pre-increment label)
// but before the final shutdown snapshot, then restores. Validates that a persistState-labeled
// (pre-increment) snapshot restores to the correct running height with restore's +1.
// (Procedure G in the test plan.)
func TestCrashMidTickRestoresCorrectly(t *testing.T) {
	w := newTestWorld(t) // SnapshotRate=1
	w.init()

	for range 3 {
		w.Tick(time.Now())
	}
	// After 3 ticks, height is 3. persistState wrote pre-increment labels 0, 1, 2 (last stored = 2).
	// Simulate a crash before the final shutdown snapshot: do not shut down through run.
	require.NoError(t, w.restore(context.Background()))
	assert.Equal(
		t,
		uint64(3),
		w.currentTick.height,
		"a persistState (pre-increment=2) snapshot from tick 3 should restore to height 3, got %d",
		w.currentTick.height,
	)
}

// TestRunLoopDebugResetSurvivesCleanRestart verifies that a debug Reset is durable without a later
// tick: a world stopped cleanly right after Reset restarts in the reset state at height 0, not from
// the pre-reset snapshot. Its shutdown writes nothing at height 0, so the Reset must persist itself.
func TestRunLoopDebugResetSurvivesCleanRestart(t *testing.T) {
	for _, async := range []bool{false, true} {
		for _, ticksAfterReset := range []int{0, 1} {
			t.Run(fmt.Sprintf("async=%t/ticks_after_reset=%d", async, ticksAfterReset), func(t *testing.T) {
				w := newTestWorld(t)
				if async {
					w.snapshotWriter.Stop(context.Background())

					w.snapshotWriter = snapshot.NewAsyncWriter(w.snapshotStorage, &w.tel)
					defer w.snapshotWriter.Stop(context.Background())
				}

				balances := w.RegisterComponent[snapshotBalance]()
				// Created outside any system, so only the pre-reset snapshot holds it.
				account := w.Create()
				balances.Set(account, snapshotBalance{Coins: 123})
				w.debug.setPaused(true)

				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()

				runCtx, stop := context.WithCancel(ctx)
				defer stop()

				runErr := make(chan error, 1)
				go func() { runErr <- w.run(runCtx) }()

				step := func() uint64 {
					reply := make(chan uint64, 1)
					w.debug.control.stepCh <- reply

					return <-reply
				}

				require.Equal(t, uint64(1), step(), "tick 0 snapshots the pre-reset entity")

				resetReply := make(chan struct{}, 1)
				w.debug.control.resetCh <- resetReply

				_, ok := <-resetReply
				require.True(t, ok, "reset should succeed while paused")

				for range ticksAfterReset {
					step()
				}

				stop()
				require.ErrorIs(t, <-runErr, context.Canceled)
				require.NoError(t, w.snapshotWriter.Drain(ctx))

				restored := newTestWorld(t)
				restored.RegisterComponent[snapshotBalance]()
				restored.useSyncSnapshotStorage(w.snapshotStorage)
				restored.init()
				require.NoError(t, restored.restore(ctx))
				assert.False(
					t,
					restored.Alive(account),
					"the reset removed the entity; restart must not restore it",
				)
				assert.Equal(t, uint64(ticksAfterReset), restored.TickHeight(),
					"restart must resume at the height the reset world reached")

				published, err := snapshot.Decode(*restored.debug.snapshot.Load())
				require.NoError(t, err)
				assert.Equal(t, uint64(0), published.GetTickHeight(), "GetState labels reset state 0, as Reset does")
			})
		}
	}
}

// memSnapshotStorage keeps the latest snapshot in memory and checks each one is a complete envelope.
// Only the test goroutine may store to it, since it asserts on t.
type memSnapshotStorage struct {
	t    *testing.T
	data []byte
}

var _ snapshot.Storage = (*memSnapshotStorage)(nil)

func (m *memSnapshotStorage) Store(_ context.Context, tick uint64, data []byte) error {
	snap, err := snapshot.Decode(data)
	require.NoError(m.t, err, "snapshot: Store bytes are not a valid Snapshot envelope")
	require.NotNil(m.t, snap.GetWorldState(), "snapshot: Store called without a world state")
	assert.Equal(m.t, tick, snap.GetTickHeight(), "snapshot: envelope tick disagrees with Store's tick")

	// Ownership of the bytes transferred at Write, so retaining them is allowed.
	m.data = data

	return nil
}

func (m *memSnapshotStorage) Load(_ context.Context) ([]byte, error) {
	if m.data == nil {
		return nil, snapshot.ErrSnapshotNotFound
	}

	return slices.Clone(m.data), nil
}

type initHP struct{ HP int }

func (initHP) Name() string { return "init_hp" }

type initSpawned struct{ E EntityID }

type initHello struct{ From string }

func (initHello) Name() string { return "init_hello" }

// initOutputsWorld is a world whose Init system creates an entity, emits a system event naming it,
// and broadcasts a client event. It counts the system events its systems handle and the client
// events it dispatches.
type initOutputsWorld struct {
	*World

	handled int
	hellos  int
}

func newInitOutputsWorld(t *testing.T) *initOutputsWorld {
	t.Helper()

	w := &initOutputsWorld{World: newTestWorld(t)}
	hp := w.RegisterComponent[initHP]()
	spawned := w.RegisterSystemEvent[initSpawned]()
	hello := w.RegisterEvent[initHello]()

	w.AddSystem(func(*World) {
		e := w.Create()
		hp.Set(e, initHP{HP: 100})
		spawned.Emit(initSpawned{E: e})
		hello.Broadcast(initHello{From: "init"})
	}, WithPhase(Init))
	w.AddSystem(func(*World) {
		for range spawned.All() {
			w.handled++
		}
	}, WithPhase(PreUpdate))
	w.events.registerHandler(eventKindDefault, func(_ context.Context, evt eventRecord) error {
		if evt.payload.name == (initHello{}).Name() {
			w.hellos++
		}

		return nil
	})
	w.init()

	return w
}

// A restarted world continues from its snapshot: the events and system events Init queued on the
// empty world went out in the world's first life, so restore drops them instead of sending them
// again mid-game. A world restored to before tick 0, as a debug reset leaves it, never sent them,
// so it keeps them.
func TestRestartDoesNotReplayInitOutputs(t *testing.T) {
	t.Run("restored mid-game", func(t *testing.T) {
		first := newInitOutputsWorld(t)
		first.Tick(time.Unix(1, 0))
		first.Tick(time.Unix(2, 0))
		require.Equal(t, 1, first.handled)
		require.Equal(t, 1, first.hellos)

		restarted := newInitOutputsWorld(t)
		restarted.useSyncSnapshotStorage(first.snapshotStorage)
		require.NoError(t, restarted.restore(context.Background()))
		restarted.Tick(time.Unix(3, 0))
		assert.Zero(t, restarted.handled, "Init's system event is not handled again")
		assert.Zero(t, restarted.hellos, "Init's client event is not sent again")
	})

	t.Run("restored to before tick 0", func(t *testing.T) {
		first := newInitOutputsWorld(t)
		first.Tick(time.Unix(1, 0))
		first.reset()
		first.snapshotWriter.Write(labelBeforeTickZero, first.encodeSnapshot(labelBeforeTickZero, time.Time{}))

		restarted := newInitOutputsWorld(t)
		restarted.useSyncSnapshotStorage(first.snapshotStorage)
		require.NoError(t, restarted.restore(context.Background()))
		restarted.Tick(time.Unix(2, 0))
		assert.Equal(t, 1, restarted.handled, "the reset world never ticked, so Init's outputs go out once")
		assert.Equal(t, 1, restarted.hellos)
	})
}

type shutdownCmd struct{ N int }

func (shutdownCmd) Name() string { return "shutdown_cmd" }

// Shutdown stops taking commands, then processes every command it already acknowledged in one last
// tick, so the final snapshot holds their effects. A command sent afterwards is refused, not
// acknowledged.
func TestRunShutdownProcessesAcknowledgedCommands(t *testing.T) {
	w := newTestWorld(t) // Ticks once a second, so no regular tick runs before the cancel below
	cmds := w.RegisterCommand[shutdownCmd]()
	effects := w.RegisterComponent[initHP]()
	w.AddSystem(func(w *World) {
		for cmd := range cmds.All() {
			effects.Set(w.Create(), initHP{HP: cmd.Payload.N})
		}
	})

	send := func() error {
		payload, err := serializeValue(shutdownCmd{N: 7})
		require.NoError(t, err)

		_, err = w.service.SendCommand(scwrAuthCtx(context.Background(), "alice"),
			connect.NewRequest(&cardinalv1.SendCommandRequest{
				Command: &iscv1.Command{Name: shutdownCmd{}.Name(), Address: w.address, Payload: payload},
			}))

		return err
	}

	require.NoError(t, send(), "acknowledged before shutdown")

	ctx, cancel := context.WithCancel(context.Background())
	cancel() // Shut down before the first regular tick

	require.ErrorIs(t, w.run(ctx), context.Canceled)

	assert.Equal(t, 1, effects.Len(), "the acknowledged command ran before the world stopped")

	restored := newTestWorld(t)
	restoredEffects := restored.RegisterComponent[initHP]()
	restored.useSyncSnapshotStorage(w.snapshotStorage)
	restored.init()
	require.NoError(t, restored.restore(context.Background()))
	assert.Equal(t, 1, restoredEffects.Len(), "the final snapshot holds its effect")

	err := send()
	assert.Equal(t, connect.CodeUnavailable, connect.CodeOf(err), "a command after shutdown is refused: %v", err)
	assert.Zero(t, w.commands.queues[w.commands.catalog[shutdownCmd{}.Name()]].len())
}
