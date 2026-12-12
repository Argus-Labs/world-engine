package fullstack_test

import (
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/pkg/next/cardinal"
)

// killed is what one kill of the shard came to.
type killed struct {
	// where says in which phase of the run the process was killed.
	where string
	// seen is the highest tick any session had applied when the process died, and next what the
	// process that was started after it said of its start.
	seen cardinal.TickNum
	next started
	// left is a copy of the journal directory as the killed process left it.
	left string
}

// lost returns how many ticks the sessions had seen that the journal did not have.
func (k killed) lost() cardinal.TickNum {
	if k.seen <= k.next.tick {
		return 0
	}

	return k.seen - k.next.tick
}

// waitFor waits until a session has applied the tick under a stream epoch.
func waitFor(t *testing.T, f *field, srv *server, epoch uint64, tick cardinal.TickNum) {
	t.Helper()

	deadline := time.Now().Add(5 * time.Minute)

	for f.highest(epoch) < tick {
		select {
		case <-srv.exited:
			require.FailNow(t, "the shard exited", "%v\n%s", srv.err, srv.out.text())
		default:
		}

		require.False(t, time.Now().After(deadline),
			"no session reached tick %d: the highest is %d", tick, f.highest(epoch))
		time.Sleep(time.Millisecond)
	}
}

// TestKillAndRestart kills the serving process twice in the middle of a run of sixteen clients,
// with SIGKILL, and starts the binary again on the same journal directory each time. The first
// kill comes in the middle of a snapshot interval, with the journal's last snapshot a hundred
// ticks old. The second comes on a snapshot tick, while that snapshot is being written, and in
// another run of the arena than the first.
//
// After each restart the clients are told a new stream epoch, take a new baseline and go on, and
// what they then hold is what the journal says. Nothing that was in the journal when a process
// died is gone or different afterwards: the directory each kill left behind is replayed, and the
// journal the run ends with has the same digest at every one of its ticks. Every command is
// answered exactly once. The binary's replay of the whole journal gives the digests this
// process's replay gives.
//
// It is not parallel: it shares its processors with the processes it starts.
func TestKillAndRestart(t *testing.T) {
	const (
		clients     = 16
		sampleEvery = 20
	)

	s := setup{
		tickRate: envInt(t, "FULLSTACK_TICK_RATE", 100),
		seats:    clients, mobs: 200, runTicks: 500, chaos: true, snapshotRate: 200,
	}
	// stretch is how long the last process serves, at least.
	stretch := cardinal.TickNum(envInt(t, "FULLSTACK_STRETCH", 600))
	every := cardinal.TickNum(s.snapshotRate)

	_, catalog := s.build(t)
	dir := t.TempDir()

	srv, one := serve(t, s, dir)
	require.True(t, one.fresh, "the first start is of a new journal")
	require.NotZero(t, one.history)

	f := &field{catalog: catalog, orders: newOrders(t, catalog), chaos: s.chaos, rough: true}
	f.url.Store(&one.url)

	players := make([]*player, clients)
	results := make([]played, clients)

	var wg sync.WaitGroup

	for i := range players {
		p := newPlayer(t, f, i)
		p.sampleEvery = sampleEvery
		players[i] = p

		t.Cleanup(p.closeIdle)

		wg.Go(func() { results[i] = p.play(behaviour(i % 3)) })
	}

	// Whatever happens, the players are let go before the test ends.
	t.Cleanup(func() {
		f.until.Store(1)
		wg.Wait()
	})

	starts := []started{one}

	// kill waits until a session has seen the tick, kills the process and starts the next.
	kill := func(where string, at cardinal.TickNum) killed {
		running := starts[len(starts)-1]

		waitFor(t, f, srv, running.streamEpoch, at)
		srv.kill()

		k := killed{where: where, seen: f.highest(running.streamEpoch), left: copyJournal(t, dir)}

		srv, k.next = serve(t, s, dir)
		f.url.Store(&k.next.url)

		starts = append(starts, k.next)

		// It is the same history, under a new stream epoch, and the same binary, which checked what
		// it replayed: every tick against the outcome the journal holds, but for the last record
		// when the kill cut its commit record off, which it ran again.
		assert.False(t, k.next.fresh)
		assert.Equal(t, one.history, k.next.history, "a restart is the same history")
		assert.Greater(t, k.next.streamEpoch, running.streamEpoch, "a restart is a new stream epoch")
		assert.Equal(t, one.simVersion, k.next.simVersion, "the same binary")
		assert.Zero(t, k.next.unverified)
		assert.Equal(t, k.next.replayed, k.next.verified+k.next.reconstructed)
		assert.LessOrEqual(t, k.next.reconstructed, 1, "only the last record goes without its outcome")

		if k.next.reconstructed == 1 {
			assert.True(t, k.next.rerun, "a reconstructed tick is the record run again")
		}

		return k
	}

	// In the middle of a snapshot interval.
	first := kill("between two snapshots", every+every/2+30)

	// On a snapshot tick: the tick's frames are with the clients before its snapshot is stored.
	// The first restart was in the arena's first run, and this one is in a later run.
	onSnapshot := (first.next.tick/every + 2) * every
	second := kill("on a snapshot tick", onSnapshot)

	kills := []killed{first, second}

	// The last process serves for a while, and is then told to stop.
	final := starts[len(starts)-1]

	waitFor(t, f, srv, final.streamEpoch, final.tick+stretch)
	f.until.Store(uint64(final.tick + stretch))
	wg.Wait()

	if t.Failed() {
		return
	}

	srv.stop()

	for i := range players {
		err := results[i].final.ended()
		require.Equal(t, connect.CodeUnavailable, connect.CodeOf(err), "player %d: %v", i, err)
		require.ErrorContains(t, err, "shutting down")
	}

	last := results[0].final.tick()

	// Every client was told each stream epoch, in order, and has the last tick with no frame
	// missing since its last baseline.
	want := make([]uint64, len(starts))
	limits := map[uint64]cardinal.TickNum{}

	for i, start := range starts {
		want[i] = start.streamEpoch

		if i+1 < len(starts) {
			limits[start.streamEpoch] = starts[i+1].tick
		}
	}

	for i, p := range players {
		l := results[i].final

		require.Equal(t, last, l.tick(), "player %d did not get the last tick", i)

		// Read under the locks, assert after: a failed assertion runs the cleanups, and the
		// player's closeIdle takes p.mu.
		p.mu.Lock()
		epochs, backwards := append([]uint64(nil), p.epochs...), p.backwards
		p.mu.Unlock()

		l.mu.Lock()
		gaps := l.mirror.Gaps()
		l.mu.Unlock()

		require.Equal(t, want, epochs, "player %d", i)
		require.Zero(t, backwards, "player %d: a mirror was told an older stream epoch than it held", i)
		require.Zero(t, gaps, "player %d missed a frame after the last restart", i)
	}

	commands, codes, kinds := requireAnswered(t, players)

	// The reference: the journal the run ended with, replayed here.
	check, beyond := newChecker(t, catalog, players, limits, last)

	replay := replayJournal(t, s, dir, check.visit)
	require.Equal(t, last, replay.last, "the journal ends at the tick the sessions ended at")
	require.Empty(t, check.samples, "the players have samples of ticks the journal does not")

	for i := range players {
		check.requireEnd(i, last, results[i].final.held())
	}

	// Nothing durable was lost: what each killed process left is still there, tick for tick.
	for i, k := range kills {
		left, open := replayLeft(t, s, k.left)

		require.Equal(t, k.next.tick, left.last, "kill %d: the next process recovered to the journal's last tick", i+1)

		for tick, digest := range left.digests {
			require.Equal(t, digest, replay.digests[tick],
				"kill %d: tick %d is not what the killed process left", i+1, tick)
		}

		// The process was killed after its last tick aborted and before the journal had stored
		// that it did. The next process ran the record again, met the same abort and logged it:
		// in the journal the run ended with, the tick's commands were answered as an aborted
		// tick's are.
		if open {
			requireAborted(t, replay, left.last)
		}

		t.Logf("kill %d, %s: the sessions had seen tick %d; the journal had ticks 1 to %d (%d ticks lost); "+
			"recovered from the snapshot of tick %d by replaying %d ticks (last record run again: %t, torn bytes: %d, "+
			"killed between the last tick's abort and its marker: %t); stream epoch %d",
			i+1, k.where, k.seen, left.last, k.lost(), k.next.snapshot, k.next.replayed, k.next.rerun,
			k.next.tornBytes, open, k.next.streamEpoch)

		assert.Less(t, k.lost(), every, "kill %d lost more than a snapshot interval", i+1)
	}

	// Every command a client has a reply for, from a tick the journal has, is in the journal with
	// that outcome. A reply from a tick that was lost with its process is a reply to a command
	// that, as far as the journal goes, never ran: the client was answered before the tick was
	// durable. A command whose reply was lost with the process was sent again to the next, which
	// does not remember it, and so may have run twice.
	var inLost, twice int

	for i, p := range players {
		for seq := uint64(1); seq <= p.seq; seq++ {
			got := p.answers[seq]
			ran := replay.ran[issued{sender: playerIdentity(i), seq: seq}]

			if limit, limited := limits[got.at.epoch]; limited && got.at.tick > limit {
				inLost++

				continue
			}

			if len(ran) > 1 {
				twice++
			}

			found := false
			for _, o := range ran {
				found = found || (o.tick <= got.at.tick && wireCode(o.code) == got.code)
			}

			require.True(t, found, "player %d: command %d was answered %v at tick %d, and the journal has %v",
				i, seq, got.code, got.at.tick, ran)
		}
	}

	var reconnects, supersedes, unexpected, sessions int

	for i := range results {
		reconnects += results[i].reconnects
		supersedes += results[i].supersedes
		unexpected += results[i].unexpected
		sessions += results[i].sessions
	}

	t.Logf("stopped at tick %d; %d commands, each answered once (%v); %d of them answered from a tick that was lost, "+
		"%d ran twice; %d samples compared, %d more were of lost ticks; %d sessions: %d reconnects, %d supersedes, "+
		"%d ended by a kill or by the shard",
		last, commands, codes, inLost, twice, check.compared, beyond, sessions, reconnects, supersedes, unexpected)
	t.Logf("commands sent %v", kinds)

	assert.Greater(t, check.compared, clients*int(last)/sampleEvery/2, "too few samples were compared")
	assert.Greater(t, final.tick, second.next.tick-1)
	assert.Greater(t, second.next.tick, cardinal.TickNum(s.runTicks), "the second kill was in the arena's first run")

	// The binary's own replay of the journal that went through both kills.
	t.Log(requireSameReplay(t, native(), s, dir, replay))
}
