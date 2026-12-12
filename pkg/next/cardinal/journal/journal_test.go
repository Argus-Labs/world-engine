package journal_test

import (
	"errors"
	"math/rand/v2"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/pkg/next/cardinal"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/journal"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/wire"
)

// history is what a run produced, by tick. Index 0 is the state before the first tick.
type history struct {
	digests  []uint64
	outcomes []outcome
	inputs   [][]cardinal.Input
}

func (h *history) last() cardinal.TickNum {
	return cardinal.TickNum(len(h.digests) - 1)
}

// drive runs ticks on a lab through its driver and adds them to the history.
func drive(tb testing.TB, l *lab, driver *journal.Driver, r *rand.Rand, mix labMix, ticks int, h *history) {
	tb.Helper()

	hash := hasher{catalog: l.catalog}

	if len(h.digests) == 0 {
		h.digests = append(h.digests, l.shard.Digest())
		h.outcomes = append(h.outcomes, outcome{})
		h.inputs = append(h.inputs, nil)
	}

	for range ticks {
		inputs := labInputs(r, mix, l.shard.TickNum()+1)

		res, err := driver.Tick(cardinal.TickInput{Inputs: inputs})
		require.NoError(tb, err)
		require.Equal(tb, h.last()+1, res.Tick)

		h.digests = append(h.digests, res.Digest)
		h.outcomes = append(h.outcomes, hash.outcomeOf(tb, res))
		h.inputs = append(h.inputs, inputs)
	}
}

// TestRecoverAfterCleanStop: a journal that was closed leaves a snapshot of its last tick, and the
// next start loads it and replays nothing.
func TestRecoverAfterCleanStop(t *testing.T) {
	t.Parallel()

	storage := journal.NewMemStorage()
	first := newLab(t)
	_, driver, recovery := first.start(t, storage, first.options())
	require.True(t, recovery.Fresh)

	var ran history

	drive(t, first, driver, rand.New(rand.NewPCG(1, 2)), labMix{poison: 60, whistle: 20}, 100, &ran)
	require.NoError(t, driver.Close(testContext(t)))

	second := newLab(t)
	j, _, recovery := second.start(t, storage, second.options())

	assert.False(t, recovery.Fresh)
	assert.Equal(t, cardinal.TickNum(100), recovery.Snapshot)
	assert.Equal(t, cardinal.TickNum(100), recovery.Tick)
	assert.Zero(t, recovery.Replayed)
	assert.False(t, recovery.Rerun)
	assert.Equal(t, first.shard.Digest(), second.shard.Digest())
	assert.Equal(t, second.shard.Digest(), second.shard.RecomputeDigest())
	require.NoError(t, j.Close(testContext(t)))
}

// TestRecoverAfterKill: a journal that was not closed is recovered from its last snapshot and its
// log, to the state the shard was in.
func TestRecoverAfterKill(t *testing.T) {
	t.Parallel()

	storage := journal.NewMemStorage()
	first := newLab(t)
	j, driver, _ := first.start(t, storage, first.options())

	var ran history

	drive(t, first, driver, rand.New(rand.NewPCG(3, 4)), labMix{poison: 60, whistle: 20}, 107, &ran)
	require.NoError(t, j.Sync(testContext(t)))
	require.Equal(t, cardinal.TickNum(107), driver.Durable())

	left := storage.Crash()

	// The last tick's commit record is in the log: every tick is replayed and checked, and none is
	// run again as a live tick.
	second := newLab(t)
	j2, _, recovery := second.start(t, left.Clone(), second.options())

	assert.Equal(t, cardinal.TickNum(96), recovery.Snapshot)
	assert.Equal(t, cardinal.TickNum(107), recovery.Tick)
	assert.Equal(t, 11, recovery.Replayed)
	assert.False(t, recovery.Rerun)
	assert.Equal(t, journal.Checks{Verified: 11}, recovery.Checks)
	assert.Equal(t, first.shard.Digest(), second.shard.Digest())
	require.NoError(t, j2.Close(testContext(t)))

	// Without it, the last tick is run again as a live tick, and logged again.
	require.Equal(t, cardinal.TickNum(107), cutLastCommit(t, left))

	third := newLab(t)
	j3, _, recovery := third.start(t, left, third.options())

	assert.Equal(t, cardinal.TickNum(107), recovery.Tick)
	assert.Equal(t, 11, recovery.Replayed)
	assert.True(t, recovery.Rerun)
	assert.Equal(t, journal.Checks{Verified: 10, Reconstructed: 1}, recovery.Checks)
	assert.Equal(t, first.shard.Digest(), third.shard.Digest())
	require.NoError(t, j3.Close(testContext(t)))
	require.NoError(t, j.Close(testContext(t)))
}

// lastLogged returns the tick of the last record a storage holds, synced or not.
func lastLogged(t *testing.T, storage journal.Storage) uint64 {
	t.Helper()

	entries, err := journal.ReadLog(testContext(t), storage)
	require.NoError(t, err)

	last := uint64(0)

	for _, e := range entries {
		if e.Kind == "record" {
			last = e.Tick
		}
	}

	return last
}

// recoveredTick returns the tick a new lab recovers to from a storage.
func recoveredTick(t *testing.T, storage journal.Storage, opts journal.Options) cardinal.TickNum {
	t.Helper()

	j, _, recovery := newLab(t).start(t, storage, opts)
	require.NoError(t, j.Close(testContext(t)))

	return recovery.Tick
}

// TestRecoverAfterKillThenMachineCrash: a process is killed with log it wrote and never synced; the
// next process recovers from all of it and carries on; then the machine dies. What the second
// process wrote continues from the first one's unsynced bytes, so the recovery has to have made
// them durable, or the log would be left with a hole in it.
func TestRecoverAfterKillThenMachineCrash(t *testing.T) {
	t.Parallel()

	const (
		killedAt  = labEvery + 7
		crashedAt = killedAt + 5
	)

	storage := journal.NewMemStorage()
	first := newLab(t)

	opts := first.options()
	opts.Sync = journal.SyncNone

	j, driver, _ := first.start(t, storage, opts)
	r := rand.New(rand.NewPCG(11, 12))

	var ran history

	// The snapshot tick's snapshot is written, which syncs the log up to it. The ticks after it
	// are then written and not synced.
	drive(t, first, driver, r, labMix{}, labEvery, &ran)
	require.NoError(t, j.Sync(testContext(t)))
	drive(t, first, driver, r, labMix{}, killedAt-labEvery, &ran)
	// Without syncing, a tick is durable as far as the journal can say once it is written, its
	// commit record with it. The last tick's commit record goes with the next tick's record, so it
	// may not be written yet; the last record is.
	require.Eventually(t, func() bool {
		return driver.Durable() >= killedAt-1 && lastLogged(t, storage) == killedAt
	}, time.Minute, time.Millisecond)

	killed := storage.Clone()
	require.Less(t, int(recoveredTick(t, storage.Crash(), first.options())), killedAt,
		"the test needs log that a crash of the machine would lose")
	require.NoError(t, j.Close(testContext(t)))

	second := newLab(t)
	j2, driver2, recovery := second.start(t, killed, opts)
	require.Equal(t, cardinal.TickNum(killedAt), recovery.Tick)

	drive(t, second, driver2, r, labMix{}, crashedAt-killedAt, &ran)
	require.NoError(t, j2.Sync(testContext(t)))
	require.Equal(t, cardinal.TickNum(crashedAt), driver2.Durable())

	crashed := killed.Crash()

	require.NoError(t, j2.Close(testContext(t)))

	third := newLab(t)
	j3, _, recovery := third.start(t, crashed, opts)

	assert.Equal(t, cardinal.TickNum(labEvery), recovery.Snapshot)
	assert.Equal(t, cardinal.TickNum(crashedAt), recovery.Tick)
	assert.Equal(t, ran.digests[crashedAt], third.shard.Digest())
	require.NoError(t, j3.Close(testContext(t)))
}

// TestSnapshotOfTheCallersBytes: Journal.Snapshot stores a state the caller encoded, and is part
// of history like any other snapshot: a recovery that starts from it starts with no resources
// built, so the live run has to lose its own at the same place, and a replay that passes it too.
func TestSnapshotOfTheCallersBytes(t *testing.T) {
	t.Parallel()

	const (
		snapshotAt = 5
		ticks      = 11
	)

	ctx := testContext(t)
	storage := journal.NewMemStorage()
	live := newLab(t)
	j, driver, _ := live.start(t, storage, live.options())
	r := rand.New(rand.NewPCG(13, 31))

	var ran history

	drive(t, live, driver, r, labMix{}, snapshotAt, &ran)

	state, err := wire.EncodeState(live.catalog, live.shard.View())
	require.NoError(t, err)

	// The bytes are of the tick the shard is at, and the journal will not file them under another.
	require.ErrorIs(t, j.Snapshot(snapshotAt-1, state), journal.ErrOptions)
	require.ErrorIs(t, j.Snapshot(snapshotAt+1, state), journal.ErrOptions)
	require.NoError(t, j.Snapshot(snapshotAt, state))

	drive(t, live, driver, r, labMix{}, ticks-snapshotAt, &ran)
	require.NoError(t, j.Sync(ctx))

	snapshots, err := storage.Snapshots(ctx)
	require.NoError(t, err)
	require.Equal(t, []uint64{0, snapshotAt}, snapshots)

	// A recovery from the snapshot arrives where the live run is.
	second := newLab(t)
	j2, _, recovery := second.start(t, storage.Clone(), second.options())

	assert.Equal(t, cardinal.TickNum(snapshotAt), recovery.Snapshot)
	assert.Equal(t, cardinal.TickNum(ticks), recovery.Tick)
	assert.Equal(t, live.shard.Digest(), second.shard.Digest())
	require.NoError(t, j2.Close(ctx))

	// So does a replay from the first tick, which passes the snapshot on its way.
	replica := newLab(t)
	hash := hasher{catalog: replica.catalog}

	err = j.Replay(replica.shard, 1, ticks, func(res cardinal.TickResult) {
		require.Equal(t, ran.outcomes[res.Tick], hash.outcomeOf(t, res), "tick %d", res.Tick)
	})
	require.NoError(t, err)
	require.NoError(t, j.Close(ctx))
}

// TestReplayReproducesEveryTick: a replay of the whole log on another shard gives, tick for tick,
// the digest, changes, events and replies of the live run.
func TestReplayReproducesEveryTick(t *testing.T) {
	t.Parallel()

	storage := journal.NewMemStorage()
	live := newLab(t)
	j, driver, _ := live.start(t, storage, live.options())

	var ran history

	drive(t, live, driver, rand.New(rand.NewPCG(5, 6)), labMix{poison: 60, whistle: 20}, 300, &ran)
	require.NoError(t, j.Sync(testContext(t)))

	for _, from := range []cardinal.TickNum{1, 2, 16, 17, 150, 300} {
		replica := newLab(t)
		hash := hasher{catalog: replica.catalog}
		next := from

		err := j.Replay(replica.shard, from, 300, func(res cardinal.TickResult) {
			require.Equal(t, next, res.Tick)
			require.Equal(t, ran.outcomes[res.Tick], hash.outcomeOf(t, res), "tick %d", res.Tick)

			next++
		})
		require.NoError(t, err)
		require.Equal(t, cardinal.TickNum(301), next)
		require.Equal(t, ran.digests[300], replica.shard.Digest())
	}

	err := j.Replay(newLab(t).shard, 1, 301, nil)
	require.ErrorIs(t, err, journal.ErrPastEnd)
	require.NoError(t, j.Close(testContext(t)))
}

// labSessions runs the lab for a number of ticks on a tape, through halts: when the shard halts,
// the journal is closed and a new shard recovers from the tape and carries on, as a restarted
// process would. It returns the digest after every tick that committed. A segment of the log may
// reach segmentBytes: zero is the journal's default, under which only a snapshot ends a segment.
func labSessions(t *testing.T, tp *tape, seed uint64, ticks int, mix labMix, segmentBytes int) []uint64 {
	t.Helper()

	r := rand.New(rand.NewPCG(seed, 99))
	l := newLab(t)

	opts := l.options()
	opts.SegmentBytes = segmentBytes

	j, driver, _ := l.start(t, tp, opts)
	digests := []uint64{l.shard.Digest()}
	halts := 0

	for len(digests) <= ticks {
		res, err := driver.Tick(cardinal.TickInput{Inputs: labInputs(r, mix, cardinal.TickNum(len(digests)))})

		if errors.Is(err, cardinal.ErrShardHalted) {
			var halt *journal.HaltError

			require.ErrorAs(t, err, &halt)
			require.NoError(t, halt.Durable)
			require.Equal(t, cardinal.TickNum(len(digests)), halt.Tick)

			halts++

			require.NoError(t, driver.Close(testContext(t)))

			l = newLab(t)
			j, driver, _ = l.start(t, tp, opts)

			require.Equal(t, digests[len(digests)-1], l.shard.Digest())

			continue
		}

		require.NoError(t, err)

		digests = append(digests, res.Digest)

		if r.IntN(11) == 0 {
			require.NoError(t, driver.Snapshot())
		}

		tp.note(driver.Durable(), l.shard.TickNum())
	}

	require.NoError(t, j.Sync(testContext(t)))
	tp.note(driver.Durable(), l.shard.TickNum())
	require.NoError(t, j.Close(testContext(t)))

	if mix.meltdown > 0 {
		require.Positive(t, halts, "the run was meant to halt at least once")
	}

	return digests
}

// TestRecoverFromEveryPrefix cuts a run's storage at every write it made, and inside every log
// write at every frame boundary and in the middle of every frame, and recovers from each cut. The
// run has aborts, halts, resets and on-demand snapshots in it.
//
// Whatever the cut, the recovered shard is in a state the run went through: its digest is the
// run's digest at the tick it recovered to. And when only what was synced survives, as after a
// crash of the machine, the recovery still reaches every tick the journal had reported durable.
//
// It does so twice: with segments that end only at a snapshot, and with segments so small that
// most ticks start one, where the cuts fall between the writes that end a segment and start the
// next.
func TestRecoverFromEveryPrefix(t *testing.T) {
	t.Parallel()

	for name, segmentBytes := range map[string]int{"a segment per snapshot": 0, "small segments": 64} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			recoverFromEveryPrefix(t, segmentBytes)
		})
	}
}

func recoverFromEveryPrefix(t *testing.T, segmentBytes int) {
	t.Helper()

	const ticks = 140

	tp := newTape()
	digests := labSessions(t, tp, 7, ticks, labMix{poison: 90, whistle: 40, meltdown: 25}, segmentBytes)
	events := tp.snapshot()

	var (
		recoveries, reruns, halts, torn int
		durable                         cardinal.TickNum
	)

	recoverFrom := func(storage *journal.MemStorage, atLeast cardinal.TickNum, where string) {
		l := newLab(t)

		opts := l.options()
		opts.SegmentBytes = segmentBytes

		j, err := journal.Open(storage, opts)
		require.NoError(t, err)

		recovery, err := j.Recover(l.shard)
		require.NoError(t, err, where)
		require.LessOrEqual(t, int(recovery.Tick), ticks, where)
		require.Equal(t, digests[recovery.Tick], l.shard.Digest(), "%s: recovered to tick %d", where, recovery.Tick)
		require.Equal(t, l.shard.Digest(), l.shard.RecomputeDigest(), where)
		require.GreaterOrEqual(t, recovery.Tick, atLeast, where)
		require.NoError(t, j.Close(testContext(t)))

		recoveries++

		if recovery.Rerun {
			reruns++
		}

		if recovery.Halt != nil {
			halts++
		}

		if recovery.TornBytes > 0 {
			torn++
		}
	}

	for n := range len(events) + 1 {
		if n > 0 && events[n-1].kind == tapeNote {
			durable = max(durable, events[n-1].durable)
		}

		where := "after write " + strconv.Itoa(n)

		// The process died between two writes: everything written is there.
		recoverFrom(rebuild(t, events, n, 0), 0, where+", process killed")
		// The machine died: only what was synced is there.
		recoverFrom(rebuild(t, events, n, 0).Crash(), durable, where+", machine crashed")

		if n == len(events) || events[n].kind != tapeAppend {
			continue
		}

		// The process died inside a log write.
		data := events[n].data
		start := 0

		for _, end := range journal.FrameEnds(data) {
			for _, cut := range []int{start + 1, (start + end) / 2, end - 1, end} {
				if cut > start && cut < len(data) {
					recoverFrom(rebuild(t, events, n, cut), 0, where+", cut at byte "+strconv.Itoa(cut))
				}
			}

			start = end
		}
	}

	segments := map[uint64]bool{}

	for _, e := range events {
		if e.kind == tapeAppend {
			segments[e.id] = true
		}
	}

	t.Logf("%d writes to %d segments, %d recoveries: %d reran the last record, %d found a halt, %d dropped torn bytes",
		len(events), len(segments), recoveries, reruns, halts, torn)

	// The run has to have exercised what the test is about.
	require.Positive(t, reruns)
	require.Positive(t, halts)
	require.Positive(t, torn)

	if segmentBytes > 0 {
		require.Greater(t, len(segments), ticks/3, "the segments were meant to be small")
	}
}
