package journal_test

import (
	"math/rand/v2"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/pkg/next/cardinal"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/journal"
)

// TestReplayTenThousandTicks: a replay of 10,000 ticks reproduces every digest, and a replay by a
// build in which one system computes something else on one tick names that tick.
func TestReplayTenThousandTicks(t *testing.T) {
	t.Parallel()

	const ticks = 10_000

	storage := journal.NewMemStorage()
	live := newLab(t)
	_, driver, _ := live.start(t, storage, live.options())

	var ran history

	drive(t, live, driver, rand.New(rand.NewPCG(10, 20)), labMix{poison: 30, whistle: 4}, ticks, &ran)
	// The stop leaves a marker with the digest of the last tick, which nothing else records.
	require.NoError(t, driver.Close(testContext(t)))

	// A journal that only replays is never recovered: it reads the storage and nothing more.
	reader, err := journal.Open(storage, live.options())
	require.NoError(t, err)

	replica := newLab(t)
	hash := hasher{catalog: replica.catalog}
	seen := 0

	err = reader.Replay(replica.shard, 1, ticks, func(res cardinal.TickResult) {
		seen++

		if got := hash.outcomeOf(t, res); got != ran.outcomes[res.Tick] {
			require.Equal(t, ran.outcomes[res.Tick], got, "tick %d", res.Tick)
		}
	})
	require.NoError(t, err)
	require.Equal(t, ticks, seen)
	require.Equal(t, live.shard.Digest(), replica.shard.Digest())

	// The tick a perturbed system changes is found whether it is the first, the last, a snapshot
	// tick or the tick after one.
	for _, at := range []cardinal.TickNum{1, labEvery, labEvery + 1, 4567, 8191, ticks - 1, ticks} {
		perturbed := newLabWith(t, labConfig{perturbAt: at})

		var last cardinal.TickNum

		err := reader.Replay(perturbed.shard, 1, ticks, func(res cardinal.TickResult) { last = res.Tick })

		var diverged *journal.DivergenceError

		require.ErrorAs(t, err, &diverged, "perturbed at tick %d", at)
		assert.Equal(t, at, diverged.Tick, "perturbed at tick %d", at)
		assert.Equal(t, at, last, "onTick sees the divergent tick and none after it")
		assert.Equal(t, diverged.Want, ran.digests[at], "the log's digest is the live run's")
		assert.NotEqual(t, diverged.Want, diverged.Got)
	}

	// A replay of a range starts from the snapshot before it, and finds a perturbation there too.
	perturbed := newLabWith(t, labConfig{perturbAt: 5500})

	var first, last cardinal.TickNum

	err = reader.Replay(perturbed.shard, 5000, 6000, func(res cardinal.TickResult) {
		if first == 0 {
			first = res.Tick
		}

		last = res.Tick
	})

	var diverged *journal.DivergenceError

	require.ErrorAs(t, err, &diverged)
	assert.Equal(t, cardinal.TickNum(5500), diverged.Tick)
	assert.Equal(t, cardinal.TickNum(5000), first)
	assert.Equal(t, cardinal.TickNum(5500), last)
}

// TestReplayWithoutAnInvalidationDiverges shows that each invalidation a replay performs is one
// the live run's state depends on: leave one kind out and the replay diverges on the first tick
// that kind of invalidation shaped. The lab's probe writes the age of its cache into state.
func TestReplayWithoutAnInvalidationDiverges(t *testing.T) {
	t.Parallel()

	const (
		ticks      = 60
		abortAt    = 23
		snapshotAt = 37
	)

	storage := journal.NewMemStorage()
	live := newLab(t)
	j, driver, _ := live.start(t, storage, live.options())
	r := rand.New(rand.NewPCG(8, 8))

	for tick := cardinal.TickNum(1); tick <= ticks; tick++ {
		inputs := labInputs(r, labMix{}, tick)

		switch tick {
		case abortAt:
			inputs = append(inputs, cardinal.Input{Sender: player("a"), Body: Poison{}})
		case snapshotAt + 1:
			// A plain tick: an abort here would rebuild the cache whatever came before.
			inputs = nil
		}

		_, err := driver.Tick(cardinal.TickInput{Inputs: inputs})
		require.NoError(t, err)

		if tick == snapshotAt {
			require.NoError(t, driver.Snapshot())
		}
	}

	require.NoError(t, j.Sync(testContext(t)))

	replay := func(skip func(*journal.Journal)) error {
		reader, err := journal.Open(storage, live.options())
		require.NoError(t, err)

		skip(reader)

		return reader.Replay(newLab(t).shard, 1, ticks, nil)
	}

	require.NoError(t, replay(func(*journal.Journal) {}))

	for name, tc := range map[string]struct {
		skip func(*journal.Journal)
		want cardinal.TickNum
	}{
		"snapshot tick": {func(j *journal.Journal) { j.SkipInvalidation(journal.SnapshotTickInvalidation) }, labEvery + 1},
		"abort":         {func(j *journal.Journal) { j.SkipInvalidation(journal.AbortInvalidation) }, abortAt},
		"on demand":     {func(j *journal.Journal) { j.SkipInvalidation(journal.MarkInvalidation) }, snapshotAt + 1},
	} {
		var diverged *journal.DivergenceError

		require.ErrorAs(t, replay(tc.skip), &diverged, name)
		assert.Equal(t, tc.want, diverged.Tick, name)
	}

	// A recovery checks the same digests. Left with only the first snapshot, it replays the whole
	// log, and refuses to go on when it does not arrive where the log says.
	left := storage.Crash()

	snapshots, err := left.Snapshots(testContext(t))
	require.NoError(t, err)

	for _, tick := range snapshots[1:] {
		require.NoError(t, left.RemoveSnapshot(testContext(t), tick))
	}

	broken, err := journal.Open(left.Clone(), live.options())
	require.NoError(t, err)

	broken.SkipInvalidation(journal.SnapshotTickInvalidation)

	var diverged *journal.DivergenceError

	_, err = broken.Recover(newLab(t).shard)
	require.ErrorAs(t, err, &diverged)
	assert.Equal(t, cardinal.TickNum(labEvery+1), diverged.Tick)

	whole := newLab(t)
	j2, _, recovery := whole.start(t, left, whole.options())

	assert.Equal(t, cardinal.TickNum(ticks), recovery.Tick)
	assert.Equal(t, live.shard.Digest(), whole.shard.Digest())
	require.NoError(t, j2.Close(testContext(t)))
	require.NoError(t, j.Close(testContext(t)))
}

// TestLogInManySegments: a limit on the size of a segment cuts the log into many, each cut before
// a tick's record so that no tick's entries lie in two segments. A replay and a recovery read
// across the cuts, and retention drops the segments below the oldest snapshot kept and no others.
func TestLogInManySegments(t *testing.T) {
	t.Parallel()

	const (
		rounds = 12
		ticks  = rounds*labEvery + 7
	)

	// One byte makes every record but the first start a segment; the other size fits a few.
	for name, segmentBytes := range map[string]int{"a segment per tick": 1, "a few ticks per segment": 400} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			ctx := testContext(t)
			storage := journal.NewMemStorage()
			live := newLab(t)

			opts := live.options()
			opts.SegmentBytes = segmentBytes
			opts.KeepSnapshots = 2

			j, driver, _ := live.start(t, storage, opts)

			var ran history

			r := rand.New(rand.NewPCG(31, 13))
			mix := labMix{poison: 80, whistle: 20}

			// Until the first snapshot is two snapshots old, nothing has been dropped.
			drive(t, live, driver, r, mix, labEvery, &ran)
			require.NoError(t, j.Sync(ctx))

			whole := storage.Clone()

			for range rounds - 1 {
				drive(t, live, driver, r, mix, labEvery, &ran)
				require.NoError(t, j.Sync(ctx))
			}

			drive(t, live, driver, r, mix, ticks-rounds*labEvery, &ran)
			require.NoError(t, j.Sync(ctx))

			// The first round's log, whole: its shape, and a replay of every tick of it.
			segments := segmentsOf(t, whole, 1, labEvery)

			if segmentBytes == 1 {
				assert.Len(t, segments, labEvery)
			} else {
				assert.Greater(t, len(segments), 2)
				assert.Less(t, len(segments), labEvery)
			}

			reader, err := journal.Open(whole, opts)
			require.NoError(t, err)

			replica := newLab(t)
			hash := hasher{catalog: replica.catalog}
			seen := 0

			err = reader.Replay(replica.shard, 1, labEvery, func(res cardinal.TickResult) {
				seen++

				require.Equal(t, ran.outcomes[res.Tick], hash.outcomeOf(t, res), "tick %d", res.Tick)
			})
			require.NoError(t, err)
			require.Equal(t, labEvery, seen)

			// The whole run's log, after retention: it starts at the oldest snapshot kept.
			const oldest = (rounds - 1) * labEvery

			snapshots, err := storage.Snapshots(ctx)
			require.NoError(t, err)
			assert.Equal(t, []uint64{oldest, rounds * labEvery}, snapshots)

			segmentsOf(t, storage, oldest+1, ticks)

			// Losing the newest snapshot leaves a recovery that reads the segments above the older one.
			left := storage.Crash()
			require.NoError(t, left.RemoveSnapshot(ctx, rounds*labEvery))

			second := newLab(t)
			j2, _, recovery := second.start(t, left, opts)

			assert.Equal(t, cardinal.TickNum(oldest), recovery.Snapshot)
			assert.Equal(t, cardinal.TickNum(ticks), recovery.Tick)
			assert.Equal(t, ticks-oldest, recovery.Replayed)
			assert.Equal(t, live.shard.Digest(), second.shard.Digest())
			require.NoError(t, j2.Close(ctx))
			require.NoError(t, j.Close(ctx))
		})
	}
}

// segmentsOf checks the shape of a storage's log, which holds the records of ticks first to last
// and no others: each segment's header names the tick before its first record, the records are
// in order with none missing, and every other entry of a tick is in the segment of its record.
// It returns the segments that hold a record.
func segmentsOf(t *testing.T, storage journal.Storage, first, last uint64) []uint64 {
	t.Helper()

	entries, err := journal.ReadLog(testContext(t), storage)
	require.NoError(t, err)

	var (
		segments []uint64
		base     uint64
		opened   bool
	)

	next := first

	for _, e := range entries {
		switch e.Kind {
		case "header":
			base, opened = e.Tick, true
		case "record":
			require.Equal(t, next, e.Tick, "segment %d", e.Segment)

			if opened {
				require.Equal(t, e.Tick-1, base, "the base of segment %d", e.Segment)

				segments = append(segments, e.Segment)
				opened = false
			}

			next++
		default:
			require.False(t, opened, "segment %d starts with a %s", e.Segment, e.Kind)
			require.Equal(t, next-1, e.Tick, "a %s in segment %d", e.Kind, e.Segment)
		}
	}

	require.Equal(t, last+1, next, "the log ends at tick %d", next-1)

	return segments
}

// TestRetentionKeepsWhatRecoveryNeeds: with a limit on snapshots, old snapshots and the segments
// only they needed are removed, a recovery still works, and a replay of a tick that is gone says
// so.
func TestRetentionKeepsWhatRecoveryNeeds(t *testing.T) {
	t.Parallel()

	storage := journal.NewMemStorage()
	live := newLab(t)

	opts := live.options()
	opts.KeepSnapshots = 2

	j, driver, _ := live.start(t, storage, opts)

	var ran history

	ctx := testContext(t)
	r := rand.New(rand.NewPCG(4, 4))

	// The run waits for storage at every snapshot tick. A writer that had fallen behind would let
	// a snapshot give way to the next, and which snapshots are left would depend on the timing.
	for range 12 {
		drive(t, live, driver, r, labMix{poison: 50, whistle: 10}, labEvery, &ran)
		require.NoError(t, j.Sync(ctx))
	}

	drive(t, live, driver, r, labMix{poison: 50, whistle: 10}, 11, &ran)
	require.NoError(t, j.Sync(ctx))

	snapshots, err := storage.Snapshots(ctx)
	require.NoError(t, err)
	assert.Equal(t, []uint64{176, 192}, snapshots)

	entries, err := journal.ReadLog(ctx, storage)
	require.NoError(t, err)
	require.Equal(t, "header", entries[0].Kind)
	assert.Equal(t, uint64(176), entries[0].Tick, "the oldest segment kept starts at the oldest snapshot kept")

	reader, err := journal.Open(storage, opts)
	require.NoError(t, err)
	require.ErrorIs(t, reader.Replay(newLab(t).shard, 100, 120, nil), journal.ErrPruned)

	replica := newLab(t)
	require.NoError(t, reader.Replay(replica.shard, 180, 203, nil))
	assert.Equal(t, live.shard.Digest(), replica.shard.Digest())

	// Losing the newest snapshot still leaves a recovery: the older one and its segments are kept.
	left := storage.Crash()
	require.NoError(t, left.RemoveSnapshot(ctx, 192))

	second := newLab(t)
	j2, _, recovery := second.start(t, left, opts)

	assert.Equal(t, cardinal.TickNum(176), recovery.Snapshot)
	assert.Equal(t, cardinal.TickNum(203), recovery.Tick)
	assert.Equal(t, live.shard.Digest(), second.shard.Digest())
	require.NoError(t, j2.Close(ctx))
	require.NoError(t, j.Close(ctx))
}
