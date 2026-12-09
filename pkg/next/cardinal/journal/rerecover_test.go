package journal_test

import (
	"fmt"
	"math/rand/v2"
	"slices"
	"strconv"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/pkg/next/cardinal"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/journal"
)

// tailKind is how the last tick of a killed process ended.
type tailKind int

const (
	// tailPlain is a tick that committed at its first attempt.
	tailPlain tailKind = iota
	// tailAborted is a tick that aborted once and committed without its commands.
	tailAborted
	// tailHalted is a committed tick followed by one that aborted twice and halted the shard.
	tailHalted
)

func (k tailKind) String() string {
	return [...]string{"committed", "aborted once", "followed by a halt"}[k]
}

// TestRecoverFromEveryPrefixOfARecovery kills the process that is recovering. A first process is
// killed with a tick durable. A second recovers it and runs a few ticks more, and every write it
// makes is taped. A third recovers from what the first left and each prefix of what the second
// wrote, cut between two writes and inside one.
//
// Whatever the cut, the third reaches at least the tick the first had made durable, in the state
// the run went through at the tick it reaches. The second process starts a segment of its own
// before it has logged anything in it, and the first's last record, which it logs again, is until
// then in the first's segment only: a reader that passed that segment over would lose a durable
// tick. A shard that was halted is reported halted by every recovery until a tick has committed
// in the place of the one that halted it.
func TestRecoverFromEveryPrefixOfARecovery(t *testing.T) {
	t.Parallel()

	// The first process is killed at a snapshot tick, at the tick after one, where its last record
	// is the first of its segment, and at ticks between.
	stops := []int{labEvery - 1, labEvery, labEvery + 1, labEvery + 2, 2*labEvery + 1, 2*labEvery + 9}

	for _, stop := range stops {
		for _, tail := range []tailKind{tailPlain, tailAborted, tailHalted} {
			// The second process goes straight on, or takes a snapshot first: the log then has a
			// marker between the first process's last record and the second's first.
			for _, marks := range []bool{false, true} {
				// The first process was killed with its last tick's commit record synced, or
				// before that record, which waits for the next tick's, was written: the second
				// then logs the last record again and runs it as a live tick. A halt leaves no
				// commit record to lose, and a snapshot tick's goes to storage before its
				// snapshot does.
				for _, open := range []bool{false, true} {
					if open && (tail == tailHalted || stop%labEvery == 0) {
						continue
					}

					name := fmt.Sprintf("killed at tick %d, %s", stop, tail)
					if marks {
						name += ", snapshot at the restart"
					}

					if open {
						name += ", commit record lost"
					}

					t.Run(name, func(t *testing.T) {
						t.Parallel()

						recoverFromEveryPrefixOfARecovery(t, stop, tail, marks, open)
					})
				}
			}
		}
	}
}

func recoverFromEveryPrefixOfARecovery(t *testing.T, stop int, tail tailKind, marks, open bool) {
	t.Helper()

	const more = 3

	ctx := testContext(t)
	r := rand.New(rand.NewPCG(uint64(stop), uint64(tail)))

	// The inputs of every tick are the same for every process that runs it.
	inputs := make([][]cardinal.Input, stop+more+1)
	for tick := 1; tick < len(inputs); tick++ {
		inputs[tick] = labInputs(r, labMix{poison: 100, whistle: 30}, cardinal.TickNum(tick))
	}

	if tail == tailAborted {
		inputs[stop] = append(inputs[stop], cardinal.Input{Sender: player("a"), Body: Poison{}})
	}

	// digests holds the state after every tick, as the first process to commit the tick left it.
	// Every later process that commits the tick has to leave the same.
	digests := map[cardinal.TickNum]uint64{}

	feed := func(l *lab, driver *journal.Driver, to int) {
		for tick := int(l.shard.TickNum()) + 1; tick <= to; tick++ {
			res, err := driver.Tick(cardinal.TickInput{Inputs: inputs[tick]})
			require.NoError(t, err)

			if want, ok := digests[res.Tick]; ok {
				require.Equal(t, want, res.Digest, "tick %d", tick)
			}

			digests[res.Tick] = res.Digest
		}
	}

	// The first process runs to the stop. Everything it logged is synced, and it is killed.
	storage := journal.NewMemStorage()
	first := newLab(t)
	j1, d1, _ := first.start(t, storage, first.options())
	digests[0] = first.shard.Digest()

	feed(first, d1, stop)

	if tail == tailHalted {
		signal := cardinal.Input{Sender: cardinal.HostIdentity, Body: Meltdown{}}

		_, err := d1.Tick(cardinal.TickInput{Inputs: append(slices.Clone(inputs[stop+1]), signal)})

		var halt *journal.HaltError

		require.ErrorAs(t, err, &halt)
		require.NoError(t, halt.Durable)
	}

	require.NoError(t, j1.Sync(ctx))
	require.Equal(t, cardinal.TickNum(stop), d1.Durable())

	left := storage.Crash()

	require.NoError(t, j1.Close(ctx))

	if open {
		require.Equal(t, cardinal.TickNum(stop), cutLastCommit(t, left))
	}

	// The second process recovers and runs on. Its writes are taped.
	tp := &tape{MemStorage: left.Clone()}
	second := newLab(t)
	j2, d2, recovery := second.start(t, tp, second.options())

	require.Equal(t, cardinal.TickNum(stop), recovery.Tick)
	require.Equal(t, digests[recovery.Tick], second.shard.Digest())
	require.Equal(t, tail == tailHalted, recovery.Halt != nil)
	require.Equal(t, open, recovery.Rerun)

	if marks {
		require.NoError(t, d2.Snapshot())
	}

	feed(second, d2, stop+more)
	require.NoError(t, j2.Sync(ctx))
	require.NoError(t, j2.Close(ctx))

	events := tp.snapshot()
	recoveries, halted := 0, 0

	// The third process recovers from what the first left and a prefix of what the second wrote.
	recoverFrom := func(storage *journal.MemStorage, where string) {
		l := newLab(t)

		j, err := journal.Open(storage, l.options())
		require.NoError(t, err)

		third, err := j.Recover(l.shard)
		require.NoError(t, err, where)
		require.GreaterOrEqual(t, int(third.Tick), stop, "%s: a durable tick was lost", where)
		require.LessOrEqual(t, int(third.Tick), stop+more, where)
		require.Equal(t, digests[third.Tick], l.shard.Digest(), "%s: recovered to tick %d", where, third.Tick)
		require.Equal(t, l.shard.Digest(), l.shard.RecomputeDigest(), where)

		if tail == tailHalted && int(third.Tick) == stop {
			require.NotNil(t, third.Halt, where)
			require.Equal(t, cardinal.TickNum(stop+1), third.Halt.Tick, where)

			halted++
		}

		// What the three processes left between them is one log: it replays from the first tick.
		replica := newLab(t)

		err = j.Replay(replica.shard, 1, third.Tick, func(res cardinal.TickResult) {
			require.Equal(t, digests[res.Tick], res.Digest, "%s: replayed tick %d", where, res.Tick)
		})
		require.NoError(t, err, where)
		require.NoError(t, j.Close(ctx))

		recoveries++
	}

	for n := range len(events) + 1 {
		where := "after write " + strconv.Itoa(n) + " of the recovery"

		// The second process died between two writes: everything it wrote is there.
		recoverFrom(replayOnto(t, left.Clone(), events, n, 0), where+", process killed")
		// The machine died: only what was synced is there.
		recoverFrom(replayOnto(t, left.Clone(), events, n, 0).Crash(), where+", machine crashed")

		if n == len(events) || events[n].kind != tapeAppend {
			continue
		}

		// The second process died inside a log write.
		data := events[n].data
		start := 0

		for _, end := range journal.FrameEnds(data) {
			for _, cut := range []int{start + 1, (start + end) / 2, end - 1, end} {
				if cut > start && cut < len(data) {
					recoverFrom(replayOnto(t, left.Clone(), events, n, cut), where+", cut at byte "+strconv.Itoa(cut))
				}
			}

			start = end
		}
	}

	require.Positive(t, recoveries)

	if tail == tailHalted {
		require.Positive(t, halted, "no cut left the halt as the last thing in the log")
	}
}
