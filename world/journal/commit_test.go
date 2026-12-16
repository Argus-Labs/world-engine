package journal_test

import (
	"math/rand/v2"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/world"
	"github.com/argus-labs/world-engine/world/journal"
)

// TestLastTickIsCheckedAgainstItsCommitRecord: every tick that commits leaves a commit record with
// the digest it reached, so the last tick of a log is checked like every other. A shard that was
// killed, and not stopped, has nothing after its last record but that commit record: without it a
// replay by a build that computes something else on the last tick passed, and a recovery by such a
// build ran the tick again and kept what it computed (the review's F1 and F2 probes).
func TestLastTickIsCheckedAgainstItsCommitRecord(t *testing.T) {
	t.Parallel()

	const ticks = labEvery + 7

	ctx := testContext(t)
	storage := journal.NewMemStorage()
	live := newLab(t)
	j, driver, _ := live.start(t, storage, live.options())

	var ran history

	drive(t, live, driver, rand.New(rand.NewPCG(91, 19)), labMix{poison: 80}, ticks, &ran)
	require.NoError(t, j.Sync(ctx))

	// Killed: the journal is not closed, so no snapshot or marker follows the last tick.
	left := storage.Crash()

	require.NoError(t, j.Close(ctx))

	reader, err := journal.Open(left.Clone(), live.options())
	require.NoError(t, err)

	// The build that wrote the log replays it, the last tick included.
	replica := newLab(t)
	require.NoError(t, reader.Replay(replica.shard, 1, ticks, nil))
	require.Equal(t, ran.digests[ticks], replica.shard.Digest())

	// A build whose systems compute something else on the last tick, and nothing else, has the same
	// schema hash and config hash. Its replay is checked, and fails at that tick.
	perturbed := newLabWith(t, labConfig{perturbAt: ticks})

	var diverged *journal.DivergenceError

	require.ErrorAs(t, reader.Replay(perturbed.shard, 1, ticks, nil), &diverged)
	assert.Equal(t, world.TickNum(ticks), diverged.Tick)
	assert.Equal(t, diverged.Want, ran.digests[ticks], "the log's digest is the live run's")
	assert.NotEqual(t, diverged.Want, diverged.Got)

	// Its recovery refuses the log instead of keeping its own outcome of the last tick.
	other := newLabWith(t, labConfig{perturbAt: ticks})

	jo, err := journal.Open(left.Clone(), other.options())
	require.NoError(t, err)

	_, err = jo.Recover(other.shard)
	require.ErrorAs(t, err, &diverged)
	assert.Equal(t, world.TickNum(ticks), diverged.Tick)

	// The writing build recovers it, and replays the last tick instead of running it again.
	same := newLab(t)
	js, _, recovery := same.start(t, left.Clone(), same.options())

	assert.Equal(t, world.TickNum(ticks), recovery.Tick)
	assert.False(t, recovery.Rerun)
	assert.Equal(t, ran.digests[ticks], same.shard.Digest())
	require.NoError(t, js.Close(ctx))
	require.NoError(t, reader.Close(ctx))
}

// TestDurableTickHasItsCommitRecord: the watermark covers a tick only once the tick's commit
// record is synced, so a crash of the machine at any moment leaves the outcome of every tick the
// journal had called durable. The commit record does not cost a sync of its own: it goes to
// storage with the next tick's record, and a loop that rests between ticks syncs once a tick.
func TestDurableTickHasItsCommitRecord(t *testing.T) {
	t.Parallel()

	const ticks = 40

	storage := journal.NewMemStorage()
	l := newLab(t)

	durableCh := make(chan struct{}, 1)

	opts := l.options()
	// No snapshot inside the run: a snapshot syncs, and so does the segment it starts.
	opts.SnapshotEvery = 1_000
	opts.OnDurable = func() {
		select {
		case durableCh <- struct{}{}:
		default:
		}
	}

	j, driver, _ := l.start(t, storage, opts)
	r := rand.New(rand.NewPCG(5, 55))
	before := j.Stats().Syncs

	// Drain any durability signal from the initial start sync before driving ticks.
	select {
	case <-durableCh:
	default:
	}

	var ran history

	for tick := world.TickNum(1); tick <= ticks; tick++ {
		drive(t, l, driver, r, labMix{}, 1, &ran)

		// Wait for the writer to finish the batch started by this tick's Append.
		select {
		case <-durableCh:
		case <-testContext(t).Done():
			t.Fatalf("timed out waiting for writer batch at tick %d", tick)
		}

		durable := driver.Durable()
		require.LessOrEqual(t, durable, tick)

		// What a crash of the machine now leaves: a commit record for every durable tick.
		committed := map[uint64]bool{}

		entries, err := journal.ReadLog(testContext(t), storage.Crash())
		require.NoError(t, err)

		for _, e := range entries {
			if e.Kind == "commit" {
				committed[e.Tick] = true
			}
		}

		for d := uint64(1); d <= uint64(durable); d++ {
			require.True(t, committed[d], "tick %d is durable and its commit record is not synced", d)
		}
	}

	// One sync a tick at most, not one for the record and one for the commit record, and one for
	// the header of the segment the first record starts: the start's snapshot ended the one before.
	assert.LessOrEqual(t, j.Stats().Syncs-before, uint64(ticks+1))

	// A Sync takes the last commit record along.
	require.NoError(t, j.Sync(testContext(t)))
	require.Equal(t, world.TickNum(ticks), driver.Durable())

	entries, err := journal.ReadLog(testContext(t), storage.Crash())
	require.NoError(t, err)
	require.Equal(t, "commit", entries[len(entries)-1].Kind)
	require.Equal(t, uint64(ticks), entries[len(entries)-1].Tick)
	require.NoError(t, j.Close(testContext(t)))
}

// TestCommitRecordWaitsForTheNextRecord: a commit record that the writer finds alone does not
// start a batch, so it costs no write and no sync of its own. It goes out with the next record, or
// with a Sync.
func TestCommitRecordWaitsForTheNextRecord(t *testing.T) {
	t.Parallel()

	ctx := testContext(t)
	storage := newGate()
	l := newLab(t)
	j, _, _ := l.start(t, storage, l.options())

	// The first record after the start's snapshot opens a segment of its own: out of the way.
	require.NoError(t, j.Append(journal.TickRecord{Tick: 1}))
	require.NoError(t, j.Sync(ctx))

	for tick := world.TickNum(2); tick <= 6; tick++ {
		before := j.Stats()

		// The writer takes the record and is held writing it; the commit record arrives meanwhile.
		storage.hold(gateAppend)
		require.NoError(t, j.Append(journal.TickRecord{Tick: tick}))
		require.Equal(t, gateAppend, <-storage.entered)
		require.NoError(t, j.Commit(tick-1, uint64(tick)))
		storage.release(gateAppend)

		require.Eventually(t, func() bool { return j.Stats().Batches > before.Batches }, time.Minute, time.Millisecond)

		// A writer that took the commit record alone would have done so by now.
		time.Sleep(10 * time.Millisecond)

		after := j.Stats()
		require.Equal(t, before.Batches+1, after.Batches, "tick %d", tick)
		require.Equal(t, before.Syncs+1, after.Syncs, "tick %d", tick)
		require.Positive(t, after.PendingBytes, "the commit record waits")
	}

	require.NoError(t, j.Sync(ctx))
	require.Zero(t, j.Stats().PendingBytes)
	assert.Equal(t, []string{"record", "commit"}, logKinds(t, storage, 5))
	require.NoError(t, j.Close(ctx))
}

// TestFlushTakesALastCommitRecordAlong: a commit record that no record follows stays pending,
// since it does not wake the writer, so a shard that stops ticking and keeps running, paused by a
// debugger, would leave its last tick short of durable for as long as it stays paused. Flush hands
// it to the writer without waiting for storage, and the writer writes and syncs it on its own.
func TestFlushTakesALastCommitRecordAlong(t *testing.T) {
	t.Parallel()

	ctx := testContext(t)
	storage := newGate()
	l := newLab(t)
	j, _, _ := l.start(t, storage, l.options())

	// The first record after the start's snapshot opens a segment of its own: out of the way.
	require.NoError(t, j.Append(journal.TickRecord{Tick: 1}))
	require.NoError(t, j.Sync(ctx))

	// Nothing pending: Flush has nothing to hand over, and starts no batch.
	before := j.Stats()
	j.Flush()
	time.Sleep(10 * time.Millisecond)
	require.Equal(t, before.Batches, j.Stats().Batches)

	// The writer takes tick 2's record and is held writing it; the commit record arrives meanwhile.
	storage.hold(gateAppend)
	require.NoError(t, j.Append(journal.TickRecord{Tick: 2}))
	require.Equal(t, gateAppend, <-storage.entered)
	require.NoError(t, j.Commit(2, 2))
	storage.release(gateAppend)
	require.Eventually(t, func() bool { return j.Stats().Batches == before.Batches+1 }, time.Minute, time.Millisecond)

	// No record follows: the commit record waits, and a crash of the machine now loses it.
	time.Sleep(10 * time.Millisecond)
	require.Positive(t, j.Stats().PendingBytes, "the commit record waits")
	require.Equal(t, []string{"record"}, logKinds(t, storage.Crash(), 2))

	// Flush returns at once, and the writer takes the commit record on its own and syncs it.
	j.Flush()
	require.Eventually(t, func() bool { return j.Stats().PendingBytes == 0 }, time.Minute, time.Millisecond)
	require.Eventually(t, func() bool {
		return len(logKinds(t, storage.Crash(), 2)) == 2
	}, time.Minute, time.Millisecond)
	assert.Equal(t, []string{"record", "commit"}, logKinds(t, storage.Crash(), 2))
	require.NoError(t, j.Close(ctx))
}

// TestDriverFlushMakesTheLastTickDurable: a driver whose shard stops ticking makes the last tick
// durable when it is flushed, without a Sync and without another tick.
func TestDriverFlushMakesTheLastTickDurable(t *testing.T) {
	t.Parallel()

	const ticks = 5

	storage := journal.NewMemStorage()
	l := newLab(t)

	opts := l.options()
	opts.SnapshotEvery = 1_000

	j, driver, _ := l.start(t, storage, opts)

	var ran history

	drive(t, l, driver, rand.New(rand.NewPCG(3, 33)), labMix{}, ticks, &ran)
	driver.Flush()

	require.Eventually(t, func() bool { return driver.Durable() == ticks }, time.Minute, time.Millisecond)

	entries, err := journal.ReadLog(testContext(t), storage.Crash())
	require.NoError(t, err)
	require.Equal(t, "commit", entries[len(entries)-1].Kind)
	require.Equal(t, uint64(ticks), entries[len(entries)-1].Tick)
	require.NoError(t, j.Close(testContext(t)))
}
