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

// TestRestoreDriftsTickHeightPerRestart verifies that a clean shutdown/restart cycle with no ticks
// leaves the running tick height at 0. Before the fix, the deferred final snapshot used the
// post-increment label and restore's unconditional +1 inflated the height by exactly 1 per restart.
func TestRestoreDriftsTickHeightPerRestart(t *testing.T) {
	w := newTestWorld(t)
	storage := w.snapshotStorage

	const zeroTickRestarts = 4
	for range zeroTickRestarts {
		w = newTestWorld(t)
		w.useSyncSnapshotStorage(storage)
		runSnapshotTicks(t, w, 0)
		require.NoError(t, w.restore(context.Background()))
	}

	assert.Equal(t, uint64(0), w.currentTick.height,
		"4 zero-tick restarts should leave height at 0, but it drifted to %d", w.currentTick.height)
}

// TestRestorePreservesTickHeightAfterTicks verifies that N real ticks followed by one clean restart
// keep the running tick height at N. Before the fix, the shifted to N+1 after a single restart.
func TestRestorePreservesTickHeightAfterTicks(t *testing.T) {
	w := newTestWorld(t)
	runSnapshotTicks(t, w, 5)
	require.NoError(t, w.restore(context.Background()))
	assert.Equal(t, uint64(5), w.currentTick.height,
		"after 5 ticks + one restart, height should still be 5, but it shifted to %d", w.currentTick.height)
}

// TestWriteFinalSnapshotSkipsWhenUnstarted verifies the final snapshot writes nothing for a
// world that never ticked, so restore loads no snapshot and leaves the height at 0.
func TestWriteFinalSnapshotSkipsWhenUnstarted(t *testing.T) {
	w := newTestWorld(t)
	runSnapshotTicks(t, w, 0)
	_, err := w.snapshotStorage.Load(context.Background())
	assert.ErrorIs(t, err, snapshot.ErrSnapshotNotFound,
		"a world that never ticked must not write a final snapshot")
}

// TestWriteFinalSnapshotLabelsPreIncrement verifies the final snapshot is labeled with the
// pre-increment height (height-1), matching persistState's convention so restore's +1 is correct.
func TestWriteFinalSnapshotLabelsPreIncrement(t *testing.T) {
	w := newTestWorld(t)
	runSnapshotTicks(t, w, 5)

	data, err := w.snapshotStorage.Load(context.Background())
	require.NoError(t, err)
	snap, err := snapshot.Decode(data)
	require.NoError(t, err)
	assert.Equal(t, uint64(4), snap.GetTickHeight(),
		"final snapshot after 5 ticks must use the pre-increment label (4), not the post-increment label (5)")
}

// TestRunLoopRestartPreservesHeight drives the real run loop (its final snapshot is the
// production shutdown path), shuts it down cleanly via context cancellation, then restores into a
// FRESH World sharing the same storage, asserting the running height is preserved across the
// restart boundary. (Procedure F in the test plan.)
func TestRunLoopRestartPreservesHeight(t *testing.T) {
	t.Setenv("LOG_LEVEL", "disabled")
	storage := &memSnapshotStorage{t: t}

	debugOn := true
	w1, err := NewWorld(WorldOptions{
		Project: "e2e-restart", ShardID: "0",
		TickRate: 1000, SnapshotStorageType: snapshot.StorageTypeNop, SnapshotRate: 1, Debug: &debugOn,
	})
	require.NoError(t, err)
	w1.useSyncSnapshotStorage(storage)

	ctx, cancel := context.WithCancel(context.Background())

	runErr := make(chan error, 1)
	go func() { runErr <- w1.run(ctx) }()

	// Pause deterministically (loop is selecting on pauseCh while not paused).
	pauseReply := make(chan uint64, 1)
	w1.debug.control.pauseCh <- pauseReply

	require.Equal(t, uint64(0), <-pauseReply, "pause should report the pre-tick height 0")

	// Step exactly 5 times.
	for i := range 5 {
		stepReply := make(chan uint64, 1)
		w1.debug.control.stepCh <- stepReply

		h := <-stepReply
		require.Equal(t, uint64(i+1), h, "step %d should report height %d", i+1, i+1)
	}

	// Clean shutdown while paused: cancel so run writes its final snapshot and returns.
	cancel()
	require.ErrorIs(t, <-runErr, context.Canceled, "run should return context.Canceled on shutdown")

	// Boot a fresh World sharing the same storage and restore (simulates a real restart).
	debugOff := false
	w2, err := NewWorld(WorldOptions{
		Project: "e2e-restart", ShardID: "0",
		TickRate: 1000, SnapshotStorageType: snapshot.StorageTypeNop, SnapshotRate: 1, Debug: &debugOff,
	})
	require.NoError(t, err)
	w2.useSyncSnapshotStorage(storage)
	w2.initECS()
	require.NoError(t, w2.restore(context.Background()))
	assert.Equal(t, uint64(5), w2.currentTick.height,
		"after 5 ticks via the real run loop + one clean restart, height should be 5, got %d", w2.currentTick.height)
}

// TestRunLoopZeroTicksStaysAtZero drives the real run loop, shuts down with ZERO ticks run, then
// restores into a fresh World, asserting the height stays 0 (does not drift to 1).
func TestRunLoopZeroTicksStaysAtZero(t *testing.T) {
	t.Setenv("LOG_LEVEL", "disabled")
	storage := &memSnapshotStorage{t: t}

	debugOn := true
	w1, err := NewWorld(WorldOptions{
		Project: "e2e-zero", ShardID: "0",
		TickRate: 1000, SnapshotStorageType: snapshot.StorageTypeNop, SnapshotRate: 1, Debug: &debugOn,
	})
	require.NoError(t, err)
	w1.useSyncSnapshotStorage(storage)

	ctx, cancel := context.WithCancel(context.Background())

	runErr := make(chan error, 1)
	go func() { runErr <- w1.run(ctx) }()

	pauseReply := make(chan uint64, 1)
	w1.debug.control.pauseCh <- pauseReply

	require.Equal(t, uint64(0), <-pauseReply)

	// Shut down immediately (zero steps).
	cancel()
	require.ErrorIs(t, <-runErr, context.Canceled)

	// No snapshot should have been written at height 0.
	_, loadErr := storage.Load(context.Background())
	require.ErrorIs(t, loadErr, snapshot.ErrSnapshotNotFound, "zero-tick run must not write a snapshot")

	debugOff := false
	w2, err := NewWorld(WorldOptions{
		Project: "e2e-zero", ShardID: "0",
		TickRate: 1000, SnapshotStorageType: snapshot.StorageTypeNop, SnapshotRate: 1, Debug: &debugOff,
	})
	require.NoError(t, err)
	w2.useSyncSnapshotStorage(storage)
	w2.initECS()
	require.NoError(t, w2.restore(context.Background()))
	assert.Equal(t, uint64(0), w2.currentTick.height,
		"after zero ticks via the real run loop + one restart, height should stay 0, got %d", w2.currentTick.height)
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

// TestRepeatRestartHeightStable ticks the world three times, then repeats the clean restart cycle
// (run shutdown + restore, no new ticks) 4 times, asserting the height does not creep +1
// per restart when no further work is done — it must stay pinned at the last completed height.
func TestRepeatRestartHeightStable(t *testing.T) {
	w := newTestWorld(t)
	runSnapshotTicks(t, w, 3)
	storage := w.snapshotStorage

	const want uint64 = 3

	for r := range 4 {
		w = newTestWorld(t)
		w.useSyncSnapshotStorage(storage)
		runSnapshotTicks(t, w, 0)
		require.NoError(t, w.restore(context.Background()))
		assert.Equal(t, want, w.currentTick.height,
			"after restart %d (no new ticks), height should stay %d, got %d", r+1, want, w.currentTick.height)
	}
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
