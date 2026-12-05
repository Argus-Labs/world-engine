package journal_test

import (
	"context"
	"math/rand/v2"
	"strconv"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/pkg/next/cardinal"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/journal"
)

// checkRange asks a journal for its range and holds it to what Range promises. A Replay of the
// whole range reproduces the history, and so does a Replay of each end alone. A Replay to the tick
// after the range runs past the end of the log. A Replay from the tick before it, when there is
// one, finds its snapshot gone.
func checkRange(t *testing.T, j *journal.Journal, ran *history) (cardinal.TickNum, cardinal.TickNum) {
	t.Helper()

	first, last, err := j.Range(testContext(t))
	require.NoError(t, err)
	require.Positive(t, first)
	require.LessOrEqual(t, first, last)

	replay := func(from, to cardinal.TickNum) error {
		replica := newLab(t)
		hash := hasher{catalog: replica.catalog}
		next := from

		err := j.Replay(replica.shard, from, to, func(res cardinal.TickResult) {
			require.Equal(t, next, res.Tick)
			require.Equal(t, ran.outcomes[res.Tick], hash.outcomeOf(t, res), "tick %d", res.Tick)

			next++
		})
		if err == nil {
			require.Equal(t, to+1, next)
		}

		return err
	}

	require.NoError(t, replay(first, last))
	require.NoError(t, replay(first, first))
	require.NoError(t, replay(last, last))

	require.ErrorIs(t, replay(first, last+1), journal.ErrPastEnd)
	require.ErrorIs(t, replay(last, last+1), journal.ErrPastEnd)
	require.ErrorIs(t, replay(last+1, last+1), journal.ErrPastEnd)

	if first > 1 {
		require.ErrorIs(t, replay(first-1, last), journal.ErrPruned)
		require.ErrorIs(t, replay(first-1, first-1), journal.ErrPruned)
	}

	return first, last
}

// TestRangeOfANewStorage: a storage that holds nothing has no range, and neither has one that a
// journal has started and not yet appended a record to. Both are told by name.
func TestRangeOfANewStorage(t *testing.T) {
	t.Parallel()

	ctx := testContext(t)
	storage := journal.NewMemStorage()
	l := newLab(t)

	j, err := journal.Open(storage, l.options())
	require.NoError(t, err)

	// Nothing at all. Range can be asked before Recover: it only reads.
	_, _, err = j.Range(ctx)
	require.ErrorIs(t, err, journal.ErrEmpty)

	recovery, err := j.Recover(l.shard)
	require.NoError(t, err)
	require.True(t, recovery.Fresh)

	// The first snapshot, a segment with its header, and no record.
	snapshots, err := storage.Snapshots(ctx)
	require.NoError(t, err)
	require.Equal(t, []uint64{0}, snapshots)

	_, _, err = j.Range(ctx)
	require.ErrorIs(t, err, journal.ErrEmpty)

	driver, err := journal.NewDriver(j, l.shard)
	require.NoError(t, err)

	var ran history

	r := rand.New(rand.NewPCG(71, 17))

	drive(t, l, driver, r, labMix{}, 1, &ran)
	require.NoError(t, j.Sync(ctx))

	first, last := checkRange(t, j, &ran)
	require.Equal(t, cardinal.TickNum(1), first)
	require.Equal(t, cardinal.TickNum(1), last)

	// A caller that has given up is not kept waiting for the storage.
	gone, cancel := context.WithCancel(ctx)
	cancel()

	_, _, err = j.Range(gone)
	require.ErrorIs(t, err, context.Canceled)

	// A clean stop leaves a snapshot of the last tick, and the range as it was: the snapshot is
	// one more to start from, and adds no tick.
	drive(t, l, driver, r, labMix{}, 4, &ran)
	require.NoError(t, driver.Close(ctx))

	reader, err := journal.Open(storage, newLab(t).options())
	require.NoError(t, err)

	first, last = checkRange(t, reader, &ran)
	require.Equal(t, cardinal.TickNum(1), first)
	require.Equal(t, cardinal.TickNum(5), last)
	require.NoError(t, reader.Close(ctx))

	// The next start appends nothing, and changes nothing.
	again := newLab(t)
	j2, _, _ := again.start(t, storage, again.options())

	first, last = checkRange(t, j2, &ran)
	require.Equal(t, cardinal.TickNum(1), first)
	require.Equal(t, cardinal.TickNum(5), last)
	require.NoError(t, j2.Close(ctx))
}

// TestRangeFollowsRetention: the range starts after the oldest snapshot the storage still holds.
// With every snapshot kept that is the first one; with the newest few kept it moves up each time
// a snapshot is written and an older one dropped. When the only snapshot left is of the log's
// last tick, there is nothing to replay.
func TestRangeFollowsRetention(t *testing.T) {
	t.Parallel()

	const ticks = 4*labEvery + 3

	for _, keep := range []int{-1, 3, 2, 1} {
		t.Run("keep "+strconv.Itoa(keep), func(t *testing.T) {
			t.Parallel()

			ctx := testContext(t)
			storage := journal.NewMemStorage()
			l := newLab(t)

			opts := l.options()
			opts.KeepSnapshots = keep

			j, driver, _ := l.start(t, storage, opts)

			var ran history

			r := rand.New(rand.NewPCG(72, uint64(keep+2)))
			moved, empty := 0, 0

			for tick := cardinal.TickNum(1); tick <= ticks; tick++ {
				drive(t, l, driver, r, labMix{poison: 60, whistle: 40}, 1, &ran)
				// Every snapshot is written before the next is asked for, so that none gives way.
				require.NoError(t, j.Sync(ctx))

				// The snapshots a journal that keeps this many holds after this tick.
				var want []uint64

				for at := uint64(0); at <= uint64(tick); at += labEvery {
					want = append(want, at)
				}

				if keep > 0 && len(want) > keep {
					want = want[len(want)-keep:]
				}

				stored, err := storage.Snapshots(ctx)
				require.NoError(t, err)
				require.Equal(t, want, stored, "tick %d", tick)

				if want[0] == uint64(tick) {
					// The one snapshot is of the last tick: the log before it cannot be replayed,
					// and there is none after it.
					_, _, err := j.Range(ctx)
					require.ErrorIs(t, err, journal.ErrEmpty, "tick %d", tick)

					empty++

					continue
				}

				first, last := checkRange(t, j, &ran)
				require.Equal(t, cardinal.TickNum(want[0]+1), first, "tick %d", tick)
				require.Equal(t, tick, last)

				if first > 1 && uint64(tick)%labEvery == 0 {
					moved++
				}
			}

			switch keep {
			case -1:
				require.Zero(t, moved+empty)
			case 1:
				require.Equal(t, 4, empty, "a snapshot tick leaves nothing to replay")
			default:
				require.Positive(t, moved, "retention moved the start")
				require.Zero(t, empty)
			}

			require.NoError(t, j.Close(ctx))
		})
	}
}

// TestRangeOfAnUncleanLog: a process that dies leaves a log whose last record is logged again by
// the recovery that follows, in a new segment, and run again. The range ends at that record's
// tick before the recovery, when only the first copy is there, and after it, when both are; and
// it goes on from there.
func TestRangeOfAnUncleanLog(t *testing.T) {
	t.Parallel()

	const died = 2*labEvery + 5

	ctx := testContext(t)
	storage := journal.NewMemStorage()
	live := newLab(t)

	opts := live.options()
	opts.KeepSnapshots = 2

	j, driver, _ := live.start(t, storage, opts)

	var ran history

	r := rand.New(rand.NewPCG(73, 37))

	for range died {
		drive(t, live, driver, r, labMix{poison: 60, whistle: 40}, 1, &ran)
		require.NoError(t, j.Sync(ctx))
	}

	// The process dies here, after its last record and before that tick's commit record, which
	// waits for the next tick's batch.
	left := storage.Clone()
	require.Equal(t, cardinal.TickNum(died), cutLastCommit(t, left))

	require.NoError(t, j.Close(ctx))

	records := func(storage journal.Storage, tick uint64) int {
		entries, err := journal.ReadLog(ctx, storage)
		require.NoError(t, err)

		n := 0

		for _, e := range entries {
			if e.Kind == "record" && e.Tick == tick {
				n++
			}
		}

		return n
	}

	// A journal that only reads what the dead process left, as a tool would.
	reader, err := journal.Open(left.Clone(), opts)
	require.NoError(t, err)

	first, last := checkRange(t, reader, &ran)
	require.Equal(t, cardinal.TickNum(labEvery+1), first)
	require.Equal(t, cardinal.TickNum(died), last)
	require.NoError(t, reader.Close(ctx))

	// The recovery runs the last record again.
	second := newLab(t)
	j2, driver2, recovery := second.start(t, left, opts)

	require.True(t, recovery.Rerun)
	require.Equal(t, cardinal.TickNum(died), recovery.Tick)
	require.Equal(t, 1, records(storage, died), "the log the first process left")
	require.Equal(t, 2, records(left, died), "the log after the recovery")

	first, last = checkRange(t, j2, &ran)
	require.Equal(t, cardinal.TickNum(labEvery+1), first)
	require.Equal(t, cardinal.TickNum(died), last, "a record logged twice is one tick")

	// And the log goes on, past the next snapshot, which moves the start.
	for tick := cardinal.TickNum(died + 1); tick <= 3*labEvery+2; tick++ {
		drive(t, second, driver2, r, labMix{poison: 60, whistle: 40}, 1, &ran)
		require.NoError(t, j2.Sync(ctx))

		first, last = checkRange(t, j2, &ran)
		require.Equal(t, tick, last)

		if tick < 3*labEvery {
			require.Equal(t, cardinal.TickNum(labEvery+1), first)
		} else {
			require.Equal(t, cardinal.TickNum(2*labEvery+1), first)
		}
	}

	require.NoError(t, j2.Close(ctx))
}

// TestRangeEndsBeforeAHaltedTick: the record of a tick that halted the shard is the last in the
// log, and the tick did not happen. The range ends at the tick before it, where a replay ends,
// until a tick commits in its place.
func TestRangeEndsBeforeAHaltedTick(t *testing.T) {
	t.Parallel()

	ctx := testContext(t)
	storage := journal.NewMemStorage()
	live := newLab(t)
	j, driver, _ := live.start(t, storage, live.options())

	var ran history

	r := rand.New(rand.NewPCG(74, 47))

	drive(t, live, driver, r, labMix{}, 4, &ran)

	_, err := driver.Tick(cardinal.TickInput{Inputs: []cardinal.Input{
		{Sender: cardinal.HostIdentity, Body: Meltdown{}},
	}})
	require.ErrorIs(t, err, cardinal.ErrShardHalted)

	// The log's last record is the halted tick's, with the marker that says so.
	entries, err := journal.ReadLog(ctx, storage)
	require.NoError(t, err)

	var lastRecord, halted uint64

	for _, e := range entries {
		switch e.Kind {
		case "record":
			lastRecord = e.Tick
		case "halt":
			halted = e.Tick
		}
	}

	require.Equal(t, uint64(5), lastRecord)
	require.Equal(t, uint64(5), halted)

	first, last := checkRange(t, j, &ran)
	require.Equal(t, cardinal.TickNum(1), first)
	require.Equal(t, cardinal.TickNum(4), last)
	require.NoError(t, driver.Close(ctx))

	// The same after a start, and after a start that appended nothing.
	for range 2 {
		again := newLab(t)
		j2, _, recovery := again.start(t, storage, again.options())

		require.NotNil(t, recovery.Halt)

		first, last = checkRange(t, j2, &ran)
		require.Equal(t, cardinal.TickNum(1), first)
		require.Equal(t, cardinal.TickNum(4), last)
		require.NoError(t, j2.Close(ctx))
	}

	// A tick commits where the halted one was, and the range takes it in.
	third := newLab(t)
	j3, driver3, _ := third.start(t, storage, third.options())

	drive(t, third, driver3, r, labMix{}, 2, &ran)
	require.NoError(t, j3.Sync(ctx))

	first, last = checkRange(t, j3, &ran)
	require.Equal(t, cardinal.TickNum(1), first)
	require.Equal(t, cardinal.TickNum(6), last)
	require.NoError(t, j3.Close(ctx))

	// With one snapshot kept, the halt's snapshot of the tick before is the only one, and a
	// storage that ends in a halt has nothing to replay.
	alone := journal.NewMemStorage()
	fourth := newLab(t)

	opts := fourth.options()
	opts.KeepSnapshots = 1

	j4, driver4, _ := fourth.start(t, alone, opts)

	for range 3 {
		_, err = driver4.Tick(cardinal.TickInput{})
		require.NoError(t, err)
	}

	_, err = driver4.Tick(cardinal.TickInput{Inputs: []cardinal.Input{
		{Sender: cardinal.HostIdentity, Body: Meltdown{}},
	}})
	require.ErrorIs(t, err, cardinal.ErrShardHalted)

	snapshots, err := alone.Snapshots(ctx)
	require.NoError(t, err)
	require.Equal(t, []uint64{3}, snapshots)

	_, _, err = j4.Range(ctx)
	require.ErrorIs(t, err, journal.ErrEmpty)
	require.NoError(t, driver4.Close(ctx))
}

// TestRangeOfALogNoJournalWrote: ticks are numbered from one. A log whose last record is of tick
// zero, and says the tick aborted twice, has no tick before it to end at: Range calls the log
// corrupt, and does not count down from zero.
func TestRangeOfALogNoJournalWrote(t *testing.T) {
	t.Parallel()

	ctx := testContext(t)
	storage := journal.NewMemStorage()
	l := newLab(t)
	_, driver, _ := l.start(t, storage, l.options())

	_, err := driver.Tick(cardinal.TickInput{})
	require.NoError(t, err)
	require.NoError(t, driver.Close(ctx))

	segments, err := storage.Segments(ctx)
	require.NoError(t, err)

	last := segments[len(segments)-1]

	reader, err := journal.Open(storage, newLab(t).options())
	require.NoError(t, err)

	first, end, err := reader.Range(ctx)
	require.NoError(t, err)
	require.Equal(t, cardinal.TickNum(1), first)
	require.Equal(t, cardinal.TickNum(1), end)

	// A record of tick zero that committed is a tick at or before the oldest snapshot.
	require.NoError(t, storage.AppendSegment(ctx, last, journal.RecordFrame(0, 0)))

	_, _, err = reader.Range(ctx)
	require.ErrorIs(t, err, journal.ErrCorrupt)

	// The same record with two aborts after it.
	require.NoError(t, storage.AppendSegment(ctx, last, journal.AbortFrame(0)))
	require.NoError(t, storage.AppendSegment(ctx, last, journal.AbortFrame(0)))

	_, _, err = reader.Range(ctx)
	require.ErrorIs(t, err, journal.ErrCorrupt)
	require.NoError(t, reader.Close(ctx))
}

// TestRangePassesOverDamagedSnapshots: a snapshot that fails its checksum, or is stored under a
// tick that is not its own, is not one a replay can start from, and the range starts after the
// oldest that is. A log with no such snapshot has no range, and says why. A storage written under
// another tick rate is refused, as Replay refuses it.
func TestRangePassesOverDamagedSnapshots(t *testing.T) {
	t.Parallel()

	const ticks = 2*labEvery + 3

	ctx := testContext(t)
	storage := journal.NewMemStorage()
	live := newLab(t)
	j, driver, _ := live.start(t, storage, live.options())

	var ran history

	r := rand.New(rand.NewPCG(75, 57))

	for range ticks {
		drive(t, live, driver, r, labMix{}, 1, &ran)
		require.NoError(t, j.Sync(ctx))
	}

	first, last := checkRange(t, j, &ran)
	require.Equal(t, cardinal.TickNum(1), first)
	require.Equal(t, cardinal.TickNum(ticks), last)

	left := storage.Clone()

	require.NoError(t, j.Close(ctx))

	// A journal that reads what was left, under the same options or others.
	reopen := func(change func(*journal.Options)) *journal.Journal {
		opts := newLab(t).options()
		change(&opts)

		reader, err := journal.Open(left, opts)
		require.NoError(t, err)

		return reader
	}

	const otherRate = 77

	same := func(*journal.Options) {}
	other := func(o *journal.Options) { o.Shard.TickRate = otherRate }

	// The first snapshot is cut short.
	whole, err := left.ReadSnapshot(ctx, 0)
	require.NoError(t, err)
	require.NoError(t, left.WriteSnapshot(ctx, 0, whole[:len(whole)/2]))

	first, last = checkRange(t, reopen(same), &ran)
	require.Equal(t, cardinal.TickNum(labEvery+1), first)
	require.Equal(t, cardinal.TickNum(ticks), last)

	// The second is sound, and is not the snapshot of the tick it is stored for.
	require.NoError(t, left.WriteSnapshot(ctx, labEvery, whole))

	first, last = checkRange(t, reopen(same), &ran)
	require.Equal(t, cardinal.TickNum(2*labEvery+1), first)
	require.Equal(t, cardinal.TickNum(ticks), last)

	// A snapshot written under another tick rate is not passed over: the storage is not this
	// journal's, and Range says so, as Replay would.
	stranger := newLab(t)
	foreign := journal.NewMemStorage()

	strangerOpts := stranger.options()
	other(&strangerOpts)

	js, _, _ := stranger.start(t, foreign, strangerOpts)
	require.NoError(t, js.Close(ctx))

	theirs, err := foreign.ReadSnapshot(ctx, 0)
	require.NoError(t, err)
	require.NoError(t, left.WriteSnapshot(ctx, 0, theirs))

	_, _, err = reopen(same).Range(ctx)
	require.ErrorIs(t, err, journal.ErrConfigMismatch)
	require.ErrorContains(t, err, "snapshot 0")

	// So is a log: here the journal is the one of another tick rate.
	_, _, err = reopen(other).Range(ctx)
	require.ErrorIs(t, err, journal.ErrConfigMismatch)
	require.ErrorContains(t, err, "record of tick "+strconv.Itoa(ticks))

	// No snapshot is left that a replay could start from, and the log has records: that is not an
	// empty storage, and is not called one.
	require.NoError(t, left.WriteSnapshot(ctx, 0, []byte("not a snapshot")))
	require.NoError(t, left.WriteSnapshot(ctx, 2*labEvery, whole[:len(whole)-1]))

	_, _, err = reopen(same).Range(ctx)
	require.ErrorIs(t, err, journal.ErrNoSnapshot)
	require.NotErrorIs(t, err, journal.ErrEmpty)

	for _, tick := range []uint64{0, labEvery, 2 * labEvery} {
		require.NoError(t, left.RemoveSnapshot(ctx, tick))
	}

	_, _, err = reopen(same).Range(ctx)
	require.ErrorIs(t, err, journal.ErrNoSnapshot)
}
