package journal_test

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/world"
	"github.com/argus-labs/world-engine/world/journal"
	"github.com/argus-labs/world-engine/world/wire"
)

// TestSnapshotFailureDoesNotLeaveOrphanMarker verifies P0-1: when Snapshot encoding/finalization
// fails (here via SnapshotExtra returning a shorter slice), no kindSnapshot marker is written to
// the log and live-vs-replay determinism holds across subsequent ticks.
func TestSnapshotFailureDoesNotLeaveOrphanMarker(t *testing.T) {
	t.Parallel()

	ctx := testContext(t)
	storage := journal.NewMemStorage()
	l := newLab(t)

	var breakExtra atomic.Bool

	opts := l.options()
	opts.SnapshotEvery = 100
	opts.SnapshotExtra = func(dst []byte, _ *world.TickResult) []byte {
		if breakExtra.Load() {
			return nil // triggers endExtra error (< from)
		}

		return append(dst, 'o', 'k')
	}

	j, driver, _ := l.start(t, storage, opts)

	for range 3 {
		_, err := driver.Tick()
		require.NoError(t, err)
	}

	// Failing Snapshot must not append kindSnapshot or invalidate live resources.
	breakExtra.Store(true)
	require.Error(t, driver.Snapshot())

	warmthBefore, ok := world.GetSingleton[Warmth](l.shard)
	require.True(t, ok)

	_, err := driver.Tick()
	require.NoError(t, err)

	warmthAfter, ok := world.GetSingleton[Warmth](l.shard)
	require.True(t, ok)
	assert.Equal(t, warmthBefore.Age+1, warmthAfter.Age, "failed snapshot must not invalidate resources")

	// Also verify Journal.Snapshot fails atomically without writing an orphan marker.
	encoded, err := wire.EncodeState(l.catalog, l.shard.View())
	require.NoError(t, err)
	require.Error(t, j.Snapshot(l.shard.TickNum(), encoded))

	_, err = driver.Tick()
	require.NoError(t, err)
	require.NoError(t, j.Sync(ctx))

	entries, err := journal.ReadLog(ctx, storage)
	require.NoError(t, err)

	for _, e := range entries {
		assert.NotEqual(t, "snapshot", e.Kind, "failed snapshot must not leave kindSnapshot marker in log")
	}

	// Replay must agree bit-for-bit with the live run (no DivergenceError from orphan invalidation).
	replica := newLab(t)
	require.NoError(t, j.Replay(replica.shard, 1, 5, nil))
	assert.Equal(t, l.shard.Digest(), replica.shard.Digest())

	// On a healthy snapshot, the marker and snapshot travel in one batch/sync.
	breakExtra.Store(false)

	syncsBefore := j.Stats().Syncs

	require.NoError(t, driver.Snapshot())
	require.NoError(t, j.Sync(ctx))
	assert.Equal(t, syncsBefore+1, j.Stats().Syncs, "marker and snapshot share one writer batch/sync")

	require.NoError(t, driver.Close(ctx))
}

// TestRecoverFailureRollsBackAndStopsWriter verifies P0-2: Recover failures both before and after
// starting the writer leave the journal unrecovered, stop any launched writer goroutine, allow
// Audit/Close/retry, and prevent NewDriver from accepting the failed journal.
func TestRecoverFailureRollsBackAndStopsWriter(t *testing.T) {
	t.Parallel()

	t.Run("pre-start failure rolls back shard binding", func(t *testing.T) {
		t.Parallel()

		ctx := testContext(t)

		storage := journal.NewMemStorage()
		first := newLab(t)
		opts := first.options()
		opts.SimVersion = [32]byte{1}

		j1, driver, _ := first.start(t, storage, opts)
		_, err := driver.Tick()
		require.NoError(t, err)
		require.NoError(t, j1.Sync(ctx))
		// Clone before closing so there is unapplied history written by version 1.
		killed := storage.Clone()

		require.NoError(t, j1.Close(ctx))

		second := newLab(t)
		badOpts := second.options()
		badOpts.SimVersion = [32]byte{2}

		j2, err := journal.Open(killed, badOpts)
		require.NoError(t, err)

		_, err = j2.Recover(second.shard)
		require.ErrorIs(t, err, journal.ErrSimVersion)

		// Shard was rolled back: NewDriver refuses, Audit accepts second.shard, and Close succeeds.
		_, err = journal.NewDriver(j2, second.shard)
		require.ErrorIs(t, err, journal.ErrNotRecovered)

		_, err = j2.Audit(second.shard, 1, 1, nil)
		require.NoError(t, err)

		// A second Recover attempt hits the real storage error again rather than ErrRecovered.
		_, err = j2.Recover(second.shard)
		require.ErrorIs(t, err, journal.ErrSimVersion)

		require.NoError(t, j2.Close(ctx))
	})

	t.Run("post-start failure stops writer goroutine and rolls back", func(t *testing.T) {
		t.Parallel()

		ctx := testContext(t)

		errSnap := errors.New("snapshot write failed")
		storage := newGate()
		storage.fail(gateSnapshot, errSnap)

		l := newLab(t)
		j, err := journal.Open(storage, l.options())
		require.NoError(t, err)

		_, err = j.Recover(l.shard)
		require.ErrorIs(t, err, errSnap)

		// Journal must not be left started or usable by NewDriver.
		_, err = journal.NewDriver(j, l.shard)
		require.ErrorIs(t, err, journal.ErrNotRecovered)
		require.ErrorIs(t, j.Sync(ctx), journal.ErrNotRecovered)

		// Close still closes storage cleanly and does not hang or return ErrClosed.
		require.NoError(t, j.Close(ctx))
		require.ErrorIs(t, j.Close(ctx), journal.ErrClosed)
	})

	t.Run("retry Recover after post-start rerun failure with queued snapshot", func(t *testing.T) {
		t.Parallel()

		ctx := testContext(t)

		const every = 4

		// Build a log whose tick 4 (a snapshot multiple) has a record without a commit record.
		seed := newLab(t)
		seedOpts := seed.options()
		seedOpts.SnapshotEvery = every

		baseStorage := journal.NewMemStorage()
		jSeed, dSeed, _ := seed.start(t, baseStorage, seedOpts)

		for range every {
			_, err := dSeed.Tick()
			require.NoError(t, err)
		}

		require.NoError(t, jSeed.Sync(ctx))

		killed := baseStorage.Clone()

		require.NoError(t, jSeed.Close(ctx))
		require.Equal(t, world.TickNum(every), cutLastCommit(t, killed))
		// Remove snapshot at tick 4 so recovery replays from tick 0 and reruns tick 4.
		require.NoError(t, killed.RemoveSnapshot(ctx, every))

		errBoom := errors.New("injected append failure during rerun")
		storage := &rerunFailStorage{
			MemStorage:     killed,
			failOnAppend:   2, // 1st is start()'s segment header, 2nd is rerun()'s tick-4 record
			enteredFail:    make(chan struct{}),
			waitBeforeFail: make(chan struct{}),
			failErr:        errBoom,
		}

		var failing atomic.Bool

		failing.Store(true)

		attempt1 := newLab(t)
		opts := attempt1.options()
		opts.SnapshotEvery = every
		opts.IOTimeout = 2 * time.Second
		// SnapshotExtra runs before commitSnapshot stages the snapshot, guaranteeing the writer
		// already took batch 1 (without the snapshot) before tick 4's snapshot is queued with
		// snapReq=1, snapDone=0.
		opts.SnapshotExtra = func(dst []byte, _ *world.TickResult) []byte {
			if failing.Load() {
				<-storage.enteredFail
			}

			return dst
		}
		opts.OnRecoveredTick = func(res world.TickResult) {
			if res.Tick == every && failing.CompareAndSwap(true, false) {
				close(storage.waitBeforeFail)
			}
		}

		j, err := journal.Open(storage, opts)
		require.NoError(t, err)

		_, err = j.Recover(attempt1.shard)
		require.ErrorIs(t, err, errBoom)

		// Rollback must reset all per-run stats cleanly.
		assert.Equal(t, journal.Stats{}, j.Stats())

		// Retrying Recover on a fresh shard must succeed promptly without deadlocking on stale
		// snapReq/syncReq counters or reporting a stale Durable() watermark.
		attempt2 := newLab(t)
		rec, err := j.Recover(attempt2.shard)
		require.NoError(t, err)
		assert.Equal(t, world.TickNum(every), rec.Tick)
		assert.Equal(t, world.TickNum(every), j.Durable())

		driver, err := journal.NewDriver(j, attempt2.shard)
		require.NoError(t, err)

		for i := 1; i <= 3; i++ {
			_, err = driver.Tick()
			require.NoError(t, err)

			d := driver.Durable()
			require.GreaterOrEqual(t, d, world.TickNum(every), "watermark regressed below recovered tick")
			require.LessOrEqual(t, d, world.TickNum(every+i))
		}

		require.NoError(t, j.Sync(ctx))
		assert.Equal(t, world.TickNum(every+3), driver.Durable())

		require.NoError(t, driver.Close(ctx))
	})

	t.Run("rollback suppresses spurious context.Canceled OnError", func(t *testing.T) {
		t.Parallel()

		ctx := testContext(t)

		const every = 4

		killed := seedCutRerunLog(t)
		storage := &cancelOnAppendStorage{
			MemStorage:   killed,
			holdOnAppend: 2,
			entered:      make(chan struct{}),
			canceled:     make(chan struct{}),
		}

		var reported errorLog

		attempt := newLab(t)
		opts := attempt.options()
		opts.SnapshotEvery = every
		opts.IOTimeout = 10 * time.Second
		opts.OnError = reported.add
		// Block until the writer is inside AppendSegment #2 waiting on ctx.Done(), then fail
		// snapshot finalization immediately so rollbackRecover cancels the in-flight writer.
		opts.SnapshotExtra = func(_ []byte, _ *world.TickResult) []byte {
			<-storage.entered
			return nil
		}

		j, err := journal.Open(storage, opts)
		require.NoError(t, err)

		_, err = j.Recover(attempt.shard)
		require.Error(t, err)

		select {
		case <-storage.canceled:
		default:
			t.Fatal("writer AppendSegment never observed context cancellation")
		}

		require.Empty(t, reported.all(), "aborted writer must not report spurious OnError")
		assert.Equal(t, journal.Stats{}, j.Stats())
		require.NoError(t, j.Close(ctx))
	})

	t.Run("retry Recover resets pendingSeq so stalled tick is not reported durable", func(t *testing.T) {
		t.Parallel()

		ctx := testContext(t)

		const every = 4

		killed := seedCutRerunLog(t)
		storage := &watermarkStorage{
			MemStorage:    killed,
			snapEntered:   make(chan struct{}),
			snapRelease:   make(chan struct{}),
			snapFinished:  make(chan struct{}),
			appendEntered: make(chan struct{}),
			appendRelease: make(chan struct{}),
		}

		attempt1 := newLab(t)
		opts := attempt1.options()
		opts.SnapshotEvery = every
		opts.IOTimeout = 400 * time.Millisecond

		j, err := journal.Open(storage, opts)
		require.NoError(t, err)

		recErr := make(chan error, 1)

		go func() {
			_, rErr := j.Recover(attempt1.shard)
			recErr <- rErr
		}()

		// Writer synced attempt 1's rerun record+commit (synced=2) and is now stalled in WriteSnapshot.
		select {
		case <-storage.snapEntered:
		case err = <-recErr:
			t.Fatalf("Recover returned before reaching WriteSnapshot: %v", err)
		case <-ctx.Done():
			t.Fatal("timed out waiting for WriteSnapshot")
		}

		select {
		case err = <-recErr:
			require.ErrorIs(t, err, context.DeadlineExceeded)
		case <-ctx.Done():
			close(storage.snapRelease)
			t.Fatal("timed out waiting for Recover to fail")
		}

		close(storage.snapRelease)

		select {
		case <-storage.snapFinished:
		case <-ctx.Done():
			t.Fatal("timed out waiting for WriteSnapshot to finish")
		}

		assert.Equal(t, journal.Stats{}, j.Stats())

		attempt2 := newLab(t)

		var rec journal.Recovery

		require.Eventually(t, func() bool {
			rec, err = j.Recover(attempt2.shard)
			return !errors.Is(err, journal.ErrFailed)
		}, 5*time.Second, time.Millisecond)
		require.NoError(t, err)
		require.Equal(t, world.TickNum(every), rec.Tick)
		require.Equal(t, world.TickNum(every), j.Durable())

		driver, err := journal.NewDriver(j, attempt2.shard)
		require.NoError(t, err)

		storage.holdAppend.Store(true)

		_, err = driver.Tick()
		require.NoError(t, err)

		select {
		case <-storage.appendEntered:
		case <-ctx.Done():
			close(storage.appendRelease)
			t.Fatal("timed out waiting for AppendSegment")
		}

		require.Equal(t, world.TickNum(every), driver.Durable(),
			"tick %d must not be reported durable while writer is stalled on AppendSegment", every+1)

		close(storage.appendRelease)
		require.NoError(t, j.Sync(ctx))
		require.Equal(t, world.TickNum(every+1), driver.Durable())
		require.NoError(t, driver.Close(ctx))
	})

	t.Run("concurrent Close and Sync during failing Recover return promptly", func(t *testing.T) {
		t.Parallel()

		const every = 4

		t.Run("concurrent Close", func(t *testing.T) {
			t.Parallel()

			ctx := testContext(t)

			killed := seedCutRerunLog(t)
			storage := &blockingAppendStorage{
				MemStorage: killed,
				holdOn:     2,
				entered:    make(chan struct{}),
				release:    make(chan struct{}),
			}

			staged := make(chan struct{})

			var once sync.Once

			attempt := newLab(t)
			opts := attempt.options()
			opts.SnapshotEvery = every
			opts.IOTimeout = 150 * time.Millisecond
			opts.SnapshotExtra = func(dst []byte, _ *world.TickResult) []byte {
				<-storage.entered
				return dst
			}
			opts.OnRecoveredTick = func(res world.TickResult) {
				if res.Tick == every {
					once.Do(func() { close(staged) })
				}
			}

			j, err := journal.Open(storage, opts)
			require.NoError(t, err)

			recErr := make(chan error, 1)

			go func() {
				_, rErr := j.Recover(attempt.shard)
				recErr <- rErr
			}()

			<-staged

			const closeBudget = 5 * time.Second

			closeCtx, cancel := context.WithTimeout(ctx, closeBudget)
			defer cancel()

			closeErr := make(chan error, 1)

			go func() { closeErr <- j.Close(closeCtx) }()

			// Recover must return on IOTimeout even before storage.release is closed, proving
			// rollbackRecover bounds its wait on the writer goroutine.
			select {
			case err = <-recErr:
				require.ErrorIs(t, err, context.DeadlineExceeded)
			case <-time.After(3 * time.Second):
				close(storage.release)
				t.Fatal("Recover waited unboundedly on stalled storage during rollback")
			}

			close(storage.release)

			select {
			case err = <-closeErr:
				require.NoError(t, err)
			case <-time.After(2 * time.Second):
				t.Fatal("concurrent Close stayed stranded after Recover rolled back")
			}

			require.True(t, storage.closed.Load())
		})

		t.Run("concurrent Sync", func(t *testing.T) {
			t.Parallel()

			ctx := testContext(t)

			killed := seedCutRerunLog(t)
			storage := &blockingAppendStorage{
				MemStorage: killed,
				holdOn:     2,
				entered:    make(chan struct{}),
				release:    make(chan struct{}),
			}

			staged := make(chan struct{})

			var once sync.Once

			attempt := newLab(t)
			opts := attempt.options()
			opts.SnapshotEvery = every
			opts.IOTimeout = 150 * time.Millisecond
			opts.SnapshotExtra = func(dst []byte, _ *world.TickResult) []byte {
				<-storage.entered
				return dst
			}
			opts.OnRecoveredTick = func(res world.TickResult) {
				if res.Tick == every {
					once.Do(func() { close(staged) })
				}
			}

			j, err := journal.Open(storage, opts)
			require.NoError(t, err)

			recErr := make(chan error, 1)

			go func() {
				_, rErr := j.Recover(attempt.shard)
				recErr <- rErr
			}()

			<-staged

			syncCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
			defer cancel()

			syncErr := make(chan error, 1)

			go func() { syncErr <- j.Sync(syncCtx) }()

			select {
			case err = <-recErr:
				require.ErrorIs(t, err, context.DeadlineExceeded)
			case <-time.After(3 * time.Second):
				close(storage.release)
				t.Fatal("Recover waited unboundedly on stalled storage during rollback")
			}

			// Concurrent Sync must wake immediately on rollback without waiting for storage.release.
			select {
			case err = <-syncErr:
				require.ErrorIs(t, err, journal.ErrNotRecovered)
			case <-time.After(2 * time.Second):
				close(storage.release)
				t.Fatal("concurrent Sync stayed stranded after Recover rolled back")
			}

			close(storage.release)
			require.NoError(t, j.Close(ctx))
		})
	})
}

func seedCutRerunLog(t *testing.T) *journal.MemStorage {
	t.Helper()

	const every = 4

	ctx := testContext(t)
	seed := newLab(t)
	seedOpts := seed.options()
	seedOpts.SnapshotEvery = every

	baseStorage := journal.NewMemStorage()
	jSeed, dSeed, _ := seed.start(t, baseStorage, seedOpts)

	for range every {
		_, err := dSeed.Tick()
		require.NoError(t, err)
	}

	require.NoError(t, jSeed.Sync(ctx))

	killed := baseStorage.Clone()

	require.NoError(t, jSeed.Close(ctx))
	require.Equal(t, world.TickNum(every), cutLastCommit(t, killed))
	require.NoError(t, killed.RemoveSnapshot(ctx, every))

	return killed
}

type blockingAppendStorage struct {
	*journal.MemStorage

	holdOn  int32
	calls   atomic.Int32
	entered chan struct{}
	release chan struct{}
	closed  atomic.Bool
}

func (s *blockingAppendStorage) AppendSegment(ctx context.Context, id uint64, data []byte) error {
	if s.calls.Add(1) == s.holdOn {
		close(s.entered)
		<-s.release
	}

	return s.MemStorage.AppendSegment(ctx, id, data)
}

func (s *blockingAppendStorage) Close() error {
	s.closed.Store(true)

	return s.MemStorage.Close()
}

type cancelOnAppendStorage struct {
	*journal.MemStorage

	holdOnAppend int32
	calls        atomic.Int32
	entered      chan struct{}
	canceled     chan struct{}
}

func (s *cancelOnAppendStorage) AppendSegment(ctx context.Context, id uint64, data []byte) error {
	if s.calls.Add(1) == s.holdOnAppend {
		close(s.entered)
		<-ctx.Done()
		close(s.canceled)

		return ctx.Err()
	}

	return s.MemStorage.AppendSegment(ctx, id, data)
}

type watermarkStorage struct {
	*journal.MemStorage

	snapCalls     atomic.Int32
	snapEntered   chan struct{}
	snapRelease   chan struct{}
	snapFinished  chan struct{}
	holdAppend    atomic.Bool
	appendOnce    sync.Once
	appendEntered chan struct{}
	appendRelease chan struct{}
}

func (s *watermarkStorage) WriteSnapshot(ctx context.Context, tick uint64, data []byte) error {
	if s.snapCalls.Add(1) == 1 {
		close(s.snapEntered)
		<-s.snapRelease

		err := s.MemStorage.WriteSnapshot(ctx, tick, data)
		close(s.snapFinished)

		return err
	}

	return s.MemStorage.WriteSnapshot(ctx, tick, data)
}

func (s *watermarkStorage) AppendSegment(ctx context.Context, id uint64, data []byte) error {
	if s.holdAppend.Load() {
		s.appendOnce.Do(func() { close(s.appendEntered) })
		<-s.appendRelease
	}

	return s.MemStorage.AppendSegment(ctx, id, data)
}

type rerunFailStorage struct {
	*journal.MemStorage

	failOnAppend   int32
	appendCalls    atomic.Int32
	enteredFail    chan struct{}
	waitBeforeFail chan struct{}
	failErr        error
}

func (s *rerunFailStorage) AppendSegment(ctx context.Context, id uint64, data []byte) error {
	if s.appendCalls.Add(1) == s.failOnAppend {
		close(s.enteredFail)

		select {
		case <-s.waitBeforeFail:
		case <-ctx.Done():
			return ctx.Err()
		}

		return s.failErr
	}

	return s.MemStorage.AppendSegment(ctx, id, data)
}

// TestRecoverConcurrentAuditHasNoDataRace verifies P0-3: calling Audit concurrently with Recover
// triggers no data race on Journal.shard under -race. Pre-building the reader shards before
// launching the goroutines ensures Audit's read of Journal.shard has no happens-before edge with
// Recover's write.
func TestRecoverConcurrentAuditHasNoDataRace(t *testing.T) {
	t.Parallel()

	ctx := testContext(t)
	storage := journal.NewMemStorage()
	seed := newLab(t)
	j1, driver, _ := seed.start(t, storage, seed.options())

	for range 5 {
		_, err := driver.Tick()
		require.NoError(t, err)
	}

	require.NoError(t, j1.Sync(ctx))

	killed := storage.Clone()

	require.NoError(t, j1.Close(ctx))

	for range 4 {
		recLab := newLab(t)
		reader := newLab(t)

		j2, err := journal.Open(killed.Clone(), recLab.options())
		require.NoError(t, err)

		ready := make(chan struct{})
		goCh := make(chan struct{})

		var wg sync.WaitGroup

		wg.Go(func() {
			close(ready)
			<-goCh

			_, auditErr := j2.Audit(reader.shard, 1, 5, nil)
			assert.NoError(t, auditErr)
		})

		<-ready
		close(goCh)

		_, err = j2.Recover(recLab.shard)
		require.NoError(t, err)

		wg.Wait()
		require.NoError(t, j2.Close(ctx))
	}
}

// ctxGate is a Storage whose AppendSegment blocks until either released or ctx is canceled.
type ctxGate struct {
	*journal.MemStorage

	entered  chan struct{}
	canceled chan struct{}
	block    atomic.Bool
}

func (g *ctxGate) AppendSegment(ctx context.Context, id uint64, data []byte) error {
	if g.block.Load() {
		select {
		case g.entered <- struct{}{}:
		default:
		}

		<-ctx.Done()

		select {
		case g.canceled <- struct{}{}:
		default:
		}

		return ctx.Err()
	}

	return g.MemStorage.AppendSegment(ctx, id, data)
}

// TestCloseDoubleBeforeRecoverWakesBackpressureAndCancelsIO verifies P0-4.
func TestCloseDoubleBeforeRecoverWakesBackpressureAndCancelsIO(t *testing.T) {
	t.Parallel()

	t.Run("double close before Recover returns ErrClosed", func(t *testing.T) {
		t.Parallel()

		ctx := testContext(t)
		l := newLab(t)
		j, err := journal.Open(journal.NewMemStorage(), l.options())
		require.NoError(t, err)

		require.NoError(t, j.Close(ctx))
		require.ErrorIs(t, j.Close(ctx), journal.ErrClosed)

		_, err = j.Recover(l.shard)
		require.ErrorIs(t, err, journal.ErrClosed)
	})

	t.Run("close wakes caller blocked in waitForSpace", func(t *testing.T) {
		t.Parallel()

		storage := newGate()
		l := newLab(t)
		opts := l.options()
		opts.PendingBytes = 64

		j, driver, _ := l.start(t, storage, opts)
		storage.hold(gateAppend)

		appendErr := make(chan error, 1)

		go func() {
			for {
				if _, err := driver.Tick(world.Input{
					Sender: world.PlayerIdentity("p"),
					Seq:    uint64(l.shard.TickNum()) + 1,
					Body:   Bump{By: 1},
				}); err != nil {
					appendErr <- err
					return
				}
			}
		}()

		require.Eventually(t, func() bool { return j.Stats().Blocked > 0 }, time.Minute, time.Millisecond)

		// Close with a long context while the writer is still blocked in storage. The blocked
		// Append must wake immediately on Close's j.change.Broadcast() before Close finishes
		// waiting for the writer.
		closed := make(chan error, 1)

		go func() { closed <- j.Close(testContext(t)) }()

		select {
		case err := <-appendErr:
			require.ErrorIs(t, err, journal.ErrClosed)
		case <-time.After(3 * time.Second):
			storage.release(gateAppend)
			t.Fatal("Close failed to wake caller blocked in waitForSpace while waiting for writer")
		}

		storage.release(gateAppend)
		require.NoError(t, <-closed)
	})

	t.Run("close timeout cancels in-flight writer IO context", func(t *testing.T) {
		t.Parallel()

		storage := &ctxGate{
			MemStorage: journal.NewMemStorage(),
			entered:    make(chan struct{}, 1),
			canceled:   make(chan struct{}, 1),
		}
		l := newLab(t)
		opts := l.options()
		opts.IOTimeout = 30 * time.Second

		j, driver, _ := l.start(t, storage, opts)
		storage.block.Store(true)

		_, err := driver.Tick()
		require.NoError(t, err)

		select {
		case <-storage.entered:
		case <-testContext(t).Done():
			t.Fatal("writer never entered AppendSegment")
		}

		closeCtx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
		defer cancel()

		err = j.Close(closeCtx)
		require.ErrorIs(t, err, context.DeadlineExceeded)

		select {
		case <-storage.canceled:
		case <-time.After(2 * time.Second):
			t.Fatal("writer IO context was not canceled on Close timeout")
		}
	})

	t.Run("close timeout during slow AppendSegment skips sync, snapshot, and OnError", func(t *testing.T) {
		t.Parallel()

		ctx := testContext(t)
		storage := &slowCloseStorage{
			MemStorage:    journal.NewMemStorage(),
			appendEntered: make(chan struct{}),
			appendRelease: make(chan struct{}),
			syncEntered:   make(chan struct{}),
			syncRelease:   make(chan struct{}),
		}

		var reported errorLog

		l := newLab(t)
		opts := l.options()
		opts.SnapshotEvery = 100
		opts.OnError = reported.add

		j, driver, _ := l.start(t, storage, opts)

		_, err := driver.Tick()
		require.NoError(t, err)
		require.NoError(t, j.Sync(ctx))

		snapsBefore := j.Stats().Snapshots
		lastSnapBefore := j.Stats().LastSnapshot

		storage.holdAppend.Store(true)
		require.NoError(t, driver.Snapshot())

		<-storage.appendEntered

		closeCtx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
		defer cancel()

		require.ErrorIs(t, j.Close(closeCtx), context.DeadlineExceeded)
		close(storage.appendRelease)

		require.Eventually(t, func() bool { return j.Stats().SnapshotErrors > 0 }, 3*time.Second, time.Millisecond)
		assert.Zero(t, storage.syncCallsAfterHold.Load(), "SyncSegment must not run after writer cancel")
		assert.Zero(t, storage.snapCallsAfterHold.Load(), "WriteSnapshot must not run after writer cancel")
		assert.Equal(t, snapsBefore, j.Stats().Snapshots, "skipped snapshot must not increment Snapshots")
		assert.Equal(t, lastSnapBefore, j.Stats().LastSnapshot, "skipped snapshot must not update LastSnapshot")
		assert.Empty(t, reported.all(), "Close timeout must not report spurious context.Canceled OnError")
	})

	t.Run("close timeout during slow SyncSegment skips snapshot and stops loop", func(t *testing.T) {
		t.Parallel()

		ctx := testContext(t)
		storage := &slowCloseStorage{
			MemStorage:    journal.NewMemStorage(),
			appendEntered: make(chan struct{}),
			appendRelease: make(chan struct{}),
			syncEntered:   make(chan struct{}),
			syncRelease:   make(chan struct{}),
		}

		var reported errorLog

		l := newLab(t)
		opts := l.options()
		opts.SnapshotEvery = 100
		opts.OnError = reported.add

		j, driver, _ := l.start(t, storage, opts)

		_, err := driver.Tick()
		require.NoError(t, err)
		require.NoError(t, j.Sync(ctx))

		snapsBefore := j.Stats().Snapshots
		lastSnapBefore := j.Stats().LastSnapshot

		storage.holdSync.Store(true)
		require.NoError(t, driver.Snapshot())

		<-storage.syncEntered

		// Queue another tick so r.pending is non-empty when SyncSegment finishes after Close cancels.
		_, err = driver.Tick()
		require.NoError(t, err)

		closeCtx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
		defer cancel()

		require.ErrorIs(t, j.Close(closeCtx), context.DeadlineExceeded)
		close(storage.syncRelease)

		require.Eventually(t, func() bool { return j.Stats().SnapshotErrors > 0 }, 3*time.Second, time.Millisecond)
		assert.Zero(t, storage.appendCallsAfterSyncHold.Load(), "writer loop must not start another batch after cancel")
		assert.Zero(t, storage.snapCallsAfterHold.Load(), "WriteSnapshot must not run after writer cancel")
		assert.Equal(t, snapsBefore, j.Stats().Snapshots, "skipped snapshot must not increment Snapshots")
		assert.Equal(t, lastSnapBefore, j.Stats().LastSnapshot, "skipped snapshot must not update LastSnapshot")
		assert.Empty(t, reported.all(), "Close timeout must not report spurious context.Canceled OnError")
	})
}

type slowCloseStorage struct {
	*journal.MemStorage

	holdAppend               atomic.Bool
	holdSync                 atomic.Bool
	syncHeld                 atomic.Bool
	appendOnce               sync.Once
	syncOnce                 sync.Once
	appendEntered            chan struct{}
	appendRelease            chan struct{}
	syncEntered              chan struct{}
	syncRelease              chan struct{}
	syncCallsAfterHold       atomic.Int32
	snapCallsAfterHold       atomic.Int32
	appendCallsAfterSyncHold atomic.Int32
}

func (s *slowCloseStorage) AppendSegment(ctx context.Context, id uint64, data []byte) error {
	if s.syncHeld.Load() {
		s.appendCallsAfterSyncHold.Add(1)
	}

	if s.holdAppend.Load() {
		s.appendOnce.Do(func() { close(s.appendEntered) })
		<-s.appendRelease
	}

	return s.MemStorage.AppendSegment(ctx, id, data)
}

func (s *slowCloseStorage) SyncSegment(ctx context.Context, id uint64) error {
	if s.holdAppend.Load() {
		s.syncCallsAfterHold.Add(1)
	}

	if s.holdSync.Load() {
		s.syncHeld.Store(true)
		s.syncOnce.Do(func() { close(s.syncEntered) })
		<-s.syncRelease
	}

	return s.MemStorage.SyncSegment(ctx, id)
}

func (s *slowCloseStorage) WriteSnapshot(ctx context.Context, tick uint64, data []byte) error {
	if s.holdAppend.Load() || s.holdSync.Load() {
		s.snapCallsAfterHold.Add(1)
	}

	return s.MemStorage.WriteSnapshot(ctx, tick, data)
}

// TestAppendRejectsOversizedFrame verifies P0-5: records exceeding the frame length limit are
// rejected without corrupting pending state, stats, or subsequent recovery.
func TestAppendRejectsOversizedFrame(t *testing.T) {
	t.Parallel()

	ctx := testContext(t)
	storage := journal.NewMemStorage()
	l := newLab(t)
	j, driver, _ := l.start(t, storage, l.options())

	_, err := driver.Tick()
	require.NoError(t, err)

	j.SetMaxFrameLen(64)

	recordsBefore := j.Stats().Records
	bytesBefore := j.Stats().Bytes

	bigInputs := make([]world.Input, 10)
	for i := range bigInputs {
		bigInputs[i] = world.Input{
			Sender: world.PlayerIdentity("alice-with-a-long-identity-name"),
			Seq:    uint64(i + 1),
			Body:   Bump{By: uint64(i + 1)},
		}
	}

	err = j.Append(journal.TickRecord{
		Tick:       l.shard.TickNum() + 1,
		PrevDigest: l.shard.Digest(),
		Inputs:     bigInputs,
	})
	require.ErrorIs(t, err, journal.ErrFrameTooLarge)
	assert.Equal(t, recordsBefore, j.Stats().Records)
	assert.Equal(t, bytesBefore, j.Stats().Bytes)

	// Subsequent normal ticks succeed and recover cleanly without truncation.
	j.SetMaxFrameLen(0)

	_, err = driver.Tick()
	require.NoError(t, err)
	require.NoError(t, driver.Close(ctx))

	second := newLab(t)
	j2, _, recovery := second.start(t, storage, second.options())
	assert.Equal(t, world.TickNum(2), recovery.Tick)
	assert.Equal(t, l.shard.Digest(), second.shard.Digest())
	require.NoError(t, j2.Close(ctx))
}

// TestOpenRejectsInvalidTickRate verifies P0-12: negative or > MaxTickRate TickRate fails Open.
func TestOpenRejectsInvalidTickRate(t *testing.T) {
	t.Parallel()

	l := newLab(t)

	for _, rate := range []int{-1, -100, world.MaxTickRate + 1} {
		opts := l.options()
		opts.World.TickRate = rate

		_, err := journal.Open(journal.NewMemStorage(), opts)
		require.ErrorIs(t, err, journal.ErrOptions, "rate=%d", rate)
		require.ErrorIs(t, err, world.ErrInvalidTickRate, "rate=%d", rate)
	}
}

type closeTrackResource struct {
	invalidations *atomic.Int32
}

func (r *closeTrackResource) Invalidate() { r.invalidations.Add(1) }

func (*closeTrackResource) Built() bool { return true }

type closeTrackSystem struct {
	Res   world.Res[*closeTrackResource]
	Panic world.Recv[Nudge]
}

func (s closeTrackSystem) Run(world.Tick) {
	_ = s.Res.Get()

	if s.Panic.Len() > 0 {
		panic("boom")
	}
}

// TestDriverCloseInvalidatesResourcesOnHaltAndFailure verifies P0-8: Driver.Close invalidates
// derived resources even when Snapshot is skipped due to shard halt or storage failure.
func TestDriverCloseInvalidatesResourcesOnHaltAndFailure(t *testing.T) {
	t.Parallel()

	newTracked := func(t *testing.T) (*world.World, journal.Options, *atomic.Int32) {
		t.Helper()

		var count atomic.Int32

		shard, err := world.New(world.Module("trk",
			world.Signal[Nudge](world.External),
			world.Resource(func() *closeTrackResource { return &closeTrackResource{invalidations: &count} }),
			world.System(closeTrackSystem{}),
		))
		require.NoError(t, err)

		schema, err := wire.Reflect(shard.Schema())
		require.NoError(t, err)

		lock := wire.NewLock(schema)
		catalog, err := wire.Bind(shard.Schema(), lock)
		require.NoError(t, err)

		return shard, journal.Options{Catalog: catalog, Lock: string(lock.Format()), SnapshotEvery: 100}, &count
	}

	t.Run("halted shard still invalidates resources on Close", func(t *testing.T) {
		t.Parallel()

		ctx := testContext(t)
		shard, opts, count := newTracked(t)
		j, err := journal.Open(journal.NewMemStorage(), opts)
		require.NoError(t, err)

		_, err = j.Recover(shard)
		require.NoError(t, err)

		driver, err := journal.NewDriver(j, shard)
		require.NoError(t, err)

		_, err = driver.Tick(world.Input{Sender: world.HostIdentity, Seq: 1, Body: Nudge{By: 1}})
		require.ErrorIs(t, err, world.ErrShardHalted)

		beforeClose := count.Load()

		require.NoError(t, driver.Close(ctx))
		assert.Greater(t, count.Load(), beforeClose, "Driver.Close must invalidate resources even after halt")
	})

	t.Run("failed journal still invalidates resources on Close", func(t *testing.T) {
		t.Parallel()

		ctx := testContext(t)
		errCh := make(chan error, 1)
		shard, opts, count := newTracked(t)
		opts.OnError = func(err error) {
			select {
			case errCh <- err:
			default:
			}
		}

		storage := newGate()
		j, err := journal.Open(storage, opts)
		require.NoError(t, err)

		_, err = j.Recover(shard)
		require.NoError(t, err)

		driver, err := journal.NewDriver(j, shard)
		require.NoError(t, err)

		storage.fail(gateAppend, errors.New("disk full"))

		_, _ = driver.Tick()

		select {
		case <-errCh:
		case <-ctx.Done():
			t.Fatal("timed out waiting for storage failure")
		}

		beforeClose := count.Load()

		require.ErrorIs(t, driver.Close(ctx), journal.ErrFailed)
		assert.Greater(t, count.Load(), beforeClose,
			"Driver.Close must invalidate resources even after storage failure")
	})
}

type staleTrackingStorage struct {
	*journal.MemStorage

	op         string
	on         int32
	calls      atomic.Int32
	entered    chan struct{}
	release    chan struct{}
	landed     chan struct{}
	inWrite    atomic.Int32
	maxInWrite atomic.Int32
	closed     atomic.Bool
	afterClose atomic.Int32
}

func newStaleTrackingStorage(m *journal.MemStorage, op string, on int32) *staleTrackingStorage {
	return &staleTrackingStorage{
		MemStorage: m,
		op:         op,
		on:         on,
		entered:    make(chan struct{}),
		release:    make(chan struct{}),
		landed:     make(chan struct{}),
	}
}

func (s *staleTrackingStorage) write(op string, apply func() error) error {
	n := s.inWrite.Add(1)
	defer s.inWrite.Add(-1)

	for {
		cur := s.maxInWrite.Load()
		if n <= cur || s.maxInWrite.CompareAndSwap(cur, n) {
			break
		}
	}

	stalled := false
	if op == s.op && s.calls.Add(1) == s.on {
		stalled = true

		close(s.entered)
		<-s.release
	}

	if s.closed.Load() {
		s.afterClose.Add(1)
	}

	err := apply()

	if stalled {
		close(s.landed)
	}

	return err
}

func (s *staleTrackingStorage) AppendSegment(ctx context.Context, id uint64, data []byte) error {
	return s.write("append", func() error { return s.MemStorage.AppendSegment(ctx, id, data) })
}

func (s *staleTrackingStorage) SyncSegment(ctx context.Context, id uint64) error {
	return s.write("sync", func() error { return s.MemStorage.SyncSegment(ctx, id) })
}

func (s *staleTrackingStorage) RemoveSegment(ctx context.Context, id uint64) error {
	return s.write("rmseg", func() error { return s.MemStorage.RemoveSegment(ctx, id) })
}

func (s *staleTrackingStorage) WriteSnapshot(ctx context.Context, tick uint64, data []byte) error {
	return s.write("snapshot", func() error { return s.MemStorage.WriteSnapshot(ctx, tick, data) })
}

func (s *staleTrackingStorage) RemoveSnapshot(ctx context.Context, tick uint64) error {
	return s.write("rmsnap", func() error { return s.MemStorage.RemoveSnapshot(ctx, tick) })
}

func (s *staleTrackingStorage) Close() error {
	s.closed.Store(true)

	return s.MemStorage.Close()
}

// TestCloseAfterRollbackTimeoutWaitsForStaleWriter verifies that when a failed Recover's
// rollbackRecover times out leaving a writer blocked in Storage, Close waits for that writer under
// ctx before closing Storage and never closes Storage behind the live writer when ctx expires first.
func TestCloseAfterRollbackTimeoutWaitsForStaleWriter(t *testing.T) {
	t.Parallel()

	t.Run("Close waits for stale writer before closing storage", func(t *testing.T) {
		t.Parallel()

		ctx := testContext(t)
		st := newStaleTrackingStorage(seedCutRerunLog(t), "append", 2)

		attempt := newLab(t)
		opts := attempt.options()
		opts.SnapshotEvery = 4
		opts.IOTimeout = 150 * time.Millisecond

		j, err := journal.Open(st, opts)
		require.NoError(t, err)

		_, err = j.Recover(attempt.shard)
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.Equal(t, int32(1), st.inWrite.Load())

		closeErr := make(chan error, 1)

		go func() { closeErr <- j.Close(ctx) }()

		select {
		case err = <-closeErr:
			close(st.release)
			t.Fatalf("Close returned early while stale writer was still in Storage: %v", err)
		case <-time.After(50 * time.Millisecond):
		}

		require.False(t, st.closed.Load(), "Storage.Close must not run while stale writer is in flight")

		close(st.release)

		select {
		case <-st.landed:
		case <-ctx.Done():
			t.Fatal("timed out waiting for stalled write to land")
		}

		select {
		case err = <-closeErr:
			require.NoError(t, err)
		case <-ctx.Done():
			t.Fatal("timed out waiting for Close to finish after stale writer exited")
		}

		require.True(t, st.closed.Load())
		require.Zero(t, st.afterClose.Load(), "no write may land after Storage.Close")
	})

	t.Run("Close returns ctx error without closing storage when ctx expires first", func(t *testing.T) {
		t.Parallel()

		ctx := testContext(t)
		st := newStaleTrackingStorage(seedCutRerunLog(t), "append", 2)

		attempt := newLab(t)
		opts := attempt.options()
		opts.SnapshotEvery = 4
		opts.IOTimeout = 150 * time.Millisecond

		j, err := journal.Open(st, opts)
		require.NoError(t, err)

		_, err = j.Recover(attempt.shard)
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.Equal(t, int32(1), st.inWrite.Load())

		closeCtx, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
		defer cancel()

		err = j.Close(closeCtx)
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.False(t, st.closed.Load(), "Storage.Close must not be called behind a live stale writer")

		close(st.release)

		select {
		case <-st.landed:
		case <-ctx.Done():
			t.Fatal("timed out waiting for stalled write to land")
		}

		require.Zero(t, st.afterClose.Load(), "no write may land after Storage.Close")
	})
}

// TestRecoverRefusesWhileStaleWriterStillRunning verifies that a timed-out rollbackRecover refuses
// retry Recover calls while the abandoned writer is still executing in Storage (preventing two
// concurrent writers), and allows recovery again once that writer finishes.
func TestRecoverRefusesWhileStaleWriterStillRunning(t *testing.T) {
	t.Parallel()

	ctx := testContext(t)

	const every = 4

	st := newStaleTrackingStorage(seedCutRerunLog(t), "append", 2)

	attempt1 := newLab(t)
	opts := attempt1.options()
	opts.SnapshotEvery = every
	opts.IOTimeout = 150 * time.Millisecond

	j, err := journal.Open(st, opts)
	require.NoError(t, err)

	_, err = j.Recover(attempt1.shard)
	require.ErrorIs(t, err, context.DeadlineExceeded)

	select {
	case <-st.entered:
	default:
		t.Fatal("stalled append was never entered")
	}

	require.Equal(t, int32(1), st.inWrite.Load())

	attempt2 := newLab(t)
	_, err = j.Recover(attempt2.shard)
	require.ErrorIs(t, err, journal.ErrFailed)
	require.Equal(t, int32(1), st.maxInWrite.Load(), "two writers must never overlap in Storage")

	close(st.release)

	select {
	case <-st.landed:
	case <-ctx.Done():
		t.Fatal("timed out waiting for stalled write to land")
	}

	var rec journal.Recovery

	require.Eventually(t, func() bool {
		rec, err = j.Recover(attempt2.shard)
		return !errors.Is(err, journal.ErrFailed)
	}, 5*time.Second, time.Millisecond)
	require.NoError(t, err)
	require.Equal(t, world.TickNum(every), rec.Tick)

	driver, err := journal.NewDriver(j, attempt2.shard)
	require.NoError(t, err)

	for range 5 {
		_, err = driver.Tick()
		require.NoError(t, err)
		require.NoError(t, j.Sync(ctx))
	}

	require.NoError(t, driver.Close(ctx))
	require.Equal(t, int32(1), st.maxInWrite.Load(), "two writers must never overlap in Storage")
	require.Zero(t, st.afterClose.Load(), "no write may land after Storage.Close")

	// Verify storage remains clean and auditable from a fresh journal.
	again := newLab(t)
	againOpts := again.options()
	againOpts.SnapshotEvery = every
	againOpts.KeepSnapshots = -1

	j2, err := journal.Open(st.Clone(), againOpts)
	require.NoError(t, err)

	rec2, err := j2.Recover(again.shard)
	require.NoError(t, err)
	require.Equal(t, attempt2.shard.TickNum(), rec2.Tick)
	require.Equal(t, attempt2.shard.Digest(), again.shard.Digest())

	first, last, err := j2.Range(ctx)
	require.NoError(t, err)

	replica := newLab(t)
	_, err = j2.Audit(replica.shard, first, last, nil)
	require.NoError(t, err)
	require.NoError(t, j2.Close(ctx))
}
