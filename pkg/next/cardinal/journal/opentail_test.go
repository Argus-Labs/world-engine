package journal_test

import (
	"errors"
	"math/rand/v2"
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/pkg/next/cardinal"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/journal"
)

// TestReplayOfALogCutOffInAnAbortingTick: a process that stops after a tick's record is stored
// and before the marker of its abort leaves a log that is silent about how the tick ended. A
// replay of that log reproduces every tick before it and reports ErrOpenTail, not a divergence,
// with the tick counted in none of the audit's checks; a build in which the tick does not panic
// replays it whole; and a recovery runs the tick again and logs the abort, after which the log
// replays to its end.
func TestReplayOfALogCutOffInAnAbortingTick(t *testing.T) {
	t.Parallel()

	storage := journal.NewMemStorage()
	l := newLab(t)

	var (
		j    *journal.Journal
		left *journal.MemStorage
	)

	// The journal calls OnAbort when a tick has aborted and before it logs that. With the tick's
	// record synced, the storage is then what a kill at that moment leaves behind.
	opts := l.options()
	opts.OnAbort = func(cardinal.TickNum, error) {
		require.NoError(t, j.Sync(testContext(t)))

		left = storage.Clone()
	}

	j, driver, _ := l.start(t, storage, opts)

	var ran history

	drive(t, l, driver, rand.New(rand.NewPCG(1, 1)), labMix{}, 5, &ran)

	_, err := driver.Tick(cardinal.TickInput{Inputs: []cardinal.Input{
		{Sender: player("a"), Seq: 1, Body: Poison{}},
		{Sender: cardinal.HostIdentity, Seq: 2, Body: Nudge{By: 2}},
	}})
	require.NoError(t, err)
	require.NotNil(t, left, "the tick did not abort")
	require.NoError(t, driver.Close(testContext(t)))
	require.Equal(t, []string{"record"}, logKinds(t, left, 6), "the cut is after the record and before the marker")

	reader, err := journal.Open(left.Clone(), l.options())
	require.NoError(t, err)

	first, last, err := reader.Range(testContext(t))
	require.NoError(t, err)
	require.Equal(t, cardinal.TickNum(1), first)
	require.Equal(t, cardinal.TickNum(6), last)

	replica := newLab(t)
	seen := 0

	err = reader.Replay(replica.shard, first, last, func(res cardinal.TickResult) {
		seen++

		assert.Equal(t, ran.digests[res.Tick], res.Digest, "tick %d", res.Tick)
	})
	require.ErrorIs(t, err, journal.ErrOpenTail)
	require.ErrorIs(t, err, cardinal.ErrTickAborted)

	_, diverged := errors.AsType[*journal.DivergenceError](err)
	require.False(t, diverged, "a tick the log says nothing about cannot diverge from it")
	require.Equal(t, 5, seen)
	require.Equal(t, cardinal.TickNum(5), replica.shard.TickNum())
	require.Equal(t, ran.digests[5], replica.shard.Digest())

	// An audit says where the replay stopped, and counts the tick that aborted in none of its checks.
	audit, err := reader.Audit(newLab(t).shard, first, last, nil)
	require.ErrorIs(t, err, journal.ErrOpenTail)
	assert.Equal(t, journal.Audit{Verified: 5, OpenTail: 6}, audit)

	// The ticks before it replay with no error at all.
	require.NoError(t, reader.Replay(newLab(t).shard, first, last-1, nil))

	// A build in which the tick does not panic commits it, and contradicts nothing.
	require.NoError(t, reader.Replay(newLabWith(t, labConfig{defused: true}).shard, first, last, nil))
	require.NoError(t, reader.Close(testContext(t)))

	// A recovery runs the tick again as the live tick it was, and logs the abort.
	recovered := newLab(t)
	again := left.Clone()
	j2, driver2, recovery := recovered.start(t, again, recovered.options())

	require.True(t, recovery.Rerun)
	require.Equal(t, cardinal.TickNum(6), recovery.Tick)
	require.NoError(t, j2.Sync(testContext(t)))
	require.Contains(t, logKinds(t, again, 6), "abort")
	require.NoError(t, driver2.Close(testContext(t)))

	closed, err := journal.Open(again, recovered.options())
	require.NoError(t, err)

	end := newLab(t)

	require.NoError(t, closed.Replay(end.shard, 1, 6, nil))
	require.Equal(t, recovered.shard.Digest(), end.shard.Digest())
	require.NoError(t, closed.Close(testContext(t)))
}

// TestReplayOfEveryPrefix: whatever a process that died left behind, a replay of it, with no
// recovery first, never reports a divergence. It replays a run with aborts, halts and resets from
// every prefix of its writes. Each replay either reaches the last tick the log holds, or stops at
// that tick with ErrOpenTail, having reproduced every tick before it.
func TestReplayOfEveryPrefix(t *testing.T) {
	t.Parallel()

	const ticks = 140

	tp := newTape()
	digests := labSessions(t, tp, 7, ticks, labMix{poison: 90, whistle: 40, meltdown: 25}, 0)
	events := tp.snapshot()

	var replays, open, whole int

	replayOf := func(storage *journal.MemStorage, where string) {
		l := newLab(t)

		j, err := journal.Open(storage, l.options())
		require.NoError(t, err, where)

		defer func() { require.NoError(t, j.Close(testContext(t)), where) }()

		first, last, err := j.Range(testContext(t))
		if errors.Is(err, journal.ErrEmpty) {
			return
		}

		require.NoError(t, err, where)

		replays++

		err = j.Replay(l.shard, first, last, func(res cardinal.TickResult) {
			require.Equal(t, digests[res.Tick], res.Digest, "%s: tick %d", where, res.Tick)
		})

		if errors.Is(err, journal.ErrOpenTail) {
			open++

			require.Equal(t, last-1, l.shard.TickNum(), where)
			require.Equal(t, digests[last-1], l.shard.Digest(), where)

			return
		}

		require.NoError(t, err, where)
		require.Equal(t, last, l.shard.TickNum(), where)

		whole++
	}

	for n := range len(events) + 1 {
		where := "after write " + strconv.Itoa(n)

		replayOf(rebuild(t, events, n, 0), where+", process killed")
		replayOf(rebuild(t, events, n, 0).Crash(), where+", machine crashed")

		if n == len(events) || events[n].kind != tapeAppend {
			continue
		}

		// The process died inside a log write, between two of its frames. How the writer groups
		// frames into writes depends on how busy the machine is: a tick's record and its abort
		// marker may share one write, and then only a cut between the two leaves the tail open.
		for _, end := range journal.FrameEnds(events[n].data) {
			if end < len(events[n].data) {
				replayOf(rebuild(t, events, n, end), where+", killed "+strconv.Itoa(end)+" bytes into the next write")
			}
		}
	}

	t.Logf("%d replays: %d to the log's last tick, %d stopped at an open tail", replays, whole, open)
	require.Positive(t, open, "no prefix ended in a tick that aborts with its marker unwritten")
	require.Positive(t, whole)
}
