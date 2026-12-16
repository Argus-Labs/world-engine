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

	ctx := testContext(t)

	t.Run("pre-start failure rolls back shard binding", func(t *testing.T) {
		t.Parallel()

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

		var (
			reported errorLog
			failing  atomic.Bool
		)

		failing.Store(true)

		attempt1 := newLab(t)
		opts := attempt1.options()
		opts.SnapshotEvery = every
		opts.IOTimeout = 2 * time.Second
		opts.OnError = reported.add
		opts.OnRecoveredTick = func(res world.TickResult) {
			// OnRecoveredTick runs strictly after rerun() committed tick 4 and queued its
			// snapshot (snapReq=1, snapDone=0). Release AppendSegment #2 to fail batch 1 now.
			if res.Tick == every && failing.CompareAndSwap(true, false) {
				<-storage.enteredFail
				close(storage.waitBeforeFail)
			}
		}

		j, err := journal.Open(storage, opts)
		require.NoError(t, err)

		_, err = j.Recover(attempt1.shard)
		require.ErrorIs(t, err, errBoom)

		// No spurious context.Canceled should have been reported during rollback.
		for _, repErr := range reported.all() {
			require.NotErrorIs(t, repErr, context.Canceled)
		}

		// Retrying Recover on a fresh shard must succeed promptly without deadlocking on stale
		// snapReq/syncReq counters or reporting a stale Durable() watermark.
		attempt2 := newLab(t)
		rec, err := j.Recover(attempt2.shard)
		require.NoError(t, err)
		assert.Equal(t, world.TickNum(every), rec.Tick)
		assert.Equal(t, world.TickNum(every), j.Durable())

		driver, err := journal.NewDriver(j, attempt2.shard)
		require.NoError(t, err)

		_, err = driver.Tick()
		require.NoError(t, err)
		require.NoError(t, j.Sync(ctx))
		assert.Equal(t, world.TickNum(every+1), driver.Durable())

		require.NoError(t, driver.Close(ctx))
	})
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
// triggers no data race on Journal.shard under -race.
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

	recLab := newLab(t)
	j2, err := journal.Open(killed, recLab.options())
	require.NoError(t, err)

	var wg sync.WaitGroup

	wg.Go(func() {
		for range 8 {
			reader := newLab(t)
			_, auditErr := j2.Audit(reader.shard, 1, 5, nil)
			assert.NoError(t, auditErr)
		}
	})

	_, err = j2.Recover(recLab.shard)
	require.NoError(t, err)

	wg.Wait()
	require.NoError(t, j2.Close(ctx))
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

		closeCtx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
		defer cancel()

		_ = j.Close(closeCtx)

		select {
		case err := <-appendErr:
			require.ErrorIs(t, err, journal.ErrClosed)
		case <-testContext(t).Done():
			t.Fatal("Close failed to wake caller blocked in waitForSpace")
		}

		storage.release(gateAppend)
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
