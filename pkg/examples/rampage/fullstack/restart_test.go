package fullstack_test

import (
	"math/rand/v2"
	"slices"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/pkg/cardinal"
)

// killed is what one kill of the shard came to.
type killed struct {
	// where is the point of its work the process died at.
	where string
	// epoch is the stream epoch of the process that was killed, and next what the process that
	// was started after it said of its start.
	epoch uint64
	next  started
	// left is a copy of the journal directory as the killed process left it, for the kills the
	// test keeps one of.
	left string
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

// windows returns the kills of a run, in order: the points of a process's work the kills are
// aimed at, one after another, with what varies between two kills at the same point drawn from r.
func windows(r *rand.Rand, kills int) []window {
	out := make([]window, kills)

	for i := range out {
		switch i % 5 {
		case 0:
			// Up to fifteen milliseconds into a sync, with the tick loop running on.
			out[i] = window{
				point: killWritten, nth: 1 + r.IntN(3), linger: time.Duration(r.IntN(15000)) * time.Microsecond,
				patience: 10 * time.Second,
			}
		case 1:
			out[i] = window{point: killSynced, nth: 1 + r.IntN(3), patience: 10 * time.Second}
		case 2:
			// A snapshot of this arena is written in about a millisecond.
			out[i] = window{
				point: killSnapshot, nth: 1, linger: time.Duration(r.IntN(2000)) * time.Microsecond,
				patience: 10 * time.Second,
			}
		case 3:
			// A tick aborts when a player trips the arena, which is every second or so. The
			// process stays in the abort for a moment, so that the journal's writer may get the
			// tick's record to the file before it dies: then the record is there and says nothing
			// of the abort.
			out[i] = window{
				point: killAbort, nth: 1, linger: time.Duration(r.IntN(5000)) * time.Microsecond,
				patience: 4 * time.Second,
			}
		default:
			out[i] = window{point: killAnywhere}
		}
	}

	return out
}

// TestKillAndRestart kills the serving process again and again in the middle of a run of sixteen
// clients, with SIGKILL, and starts it again on the same journal directory each time. Each kill
// is aimed at one point of the process's work (see the kill points): with a batch of records
// written and not synced, with the sync done and nobody told, while a snapshot is written, in a
// tick that aborted, and at no point in particular.
//
// The clients keep their sequence spaces: they say so in their hellos, and after every restart
// each sends again, under the numbers they had, every command it has no reply to. A client that
// is told its space is gone sends them all the same, which the protocol says it must not, so
// that a shard that forgot a command it ran is caught running it again.
//
// The clients send both kinds of command in the same ticks: Cast, which the game declares
// durable, and the others, which are not.
//
// What the test holds the shard to:
//
//   - No command ran twice, of either kind. The journal the run ends with is replayed, and every
//     command a client sent is in it once at most.
//   - No durable command was answered from a tick that was lost: a reply a client holds to one
//     is of a tick the next process still had. Nor did any reply a tick gave to one come in a
//     frame.
//   - A command that is not durable may have been answered from a tick that was lost: a lost
//     acknowledgement. Its client does not send it again, and it is in no tick the journal has.
//     The test counts them, and the sessions that saw state of lost ticks, and asserts neither: a
//     run that kills where the journal has not caught up has some.
//   - A client that had a reply in its sequence space from a tick the journal kept is told the
//     same reconnect token after the restart.
//   - Every command is answered exactly once, with the outcome the journal has for it, unless its
//     acknowledgement was lost.
//   - Nothing that was in the journal when a process died is gone or different afterwards: the
//     directory a kill left behind is replayed, and the journal the run ends with has the same
//     digest at every one of its ticks.
//
// FULLSTACK_KILLS is how many times the process is killed, FULLSTACK_SEED what the kills are
// drawn from, and FULLSTACK_TICK_RATE and FULLSTACK_STRETCH the pace and how long the last
// process serves.
//
// It is not parallel: it shares its processors with the processes it starts.
func TestKillAndRestart(t *testing.T) {
	const (
		clients = 16
		// keepLeft is how many of the directories the kills leave behind are kept and replayed:
		// one of each kill point.
		keepLeft = 5
	)

	kills := envInt(t, "FULLSTACK_KILLS", 10)

	s := setup{
		tickRate: envInt(t, "FULLSTACK_TICK_RATE", 100),
		seats:    clients, mobs: 200, runTicks: 500, chaos: true, snapshotRate: 100,
	}
	// stretch is how long the last process serves, at least.
	stretch := cardinal.TickNum(envInt(t, "FULLSTACK_STRETCH", 300))
	// A long run keeps as many samples of what the mirrors held as a short one.
	sampleEvery := cardinal.TickNum(20 * max(1, kills/10))

	r := rand.New(rand.NewPCG(uint64(envInt(t, "FULLSTACK_SEED", 1)), 0x6b696c6c))
	plan := append(windows(r, kills), window{})

	_, catalog := s.build(t)
	dir := t.TempDir()

	srv, one := serveArmed(t, s, dir, plan[0])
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
	died := make([]killed, 0, kills)
	where := map[string]int{}

	for i := range kills {
		running := starts[len(starts)-1]

		// The sessions play under the process for a while, and then it dies.
		waitFor(t, f, srv, running.streamEpoch, running.tick+cardinal.TickNum(40+r.IntN(80)))

		k := killed{where: srv.end(plan[i]), epoch: running.streamEpoch}
		where[k.where]++

		if i < keepLeft {
			k.left = copyJournal(t, dir)
		}

		srv, k.next = serveArmed(t, s, dir, plan[i+1])
		f.url.Store(&k.next.url)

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

		starts = append(starts, k.next)
		died = append(died, k)
	}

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

	// Every client was told the stream epochs in order, the last one among them, and has the last
	// tick with no frame missing since its last baseline. A process that was killed soon after it
	// started may have had no session of some client.
	want := make([]uint64, len(starts))
	limits := map[uint64]cardinal.TickNum{}

	for i, start := range starts {
		want[i] = start.streamEpoch

		if i+1 < len(starts) {
			limits[start.streamEpoch] = starts[i+1].tick
		}
	}

	var (
		told spaces
		// forgotten counts the tokens told in place of a space a client had replies in from ticks
		// the journal kept, and overLost the ones told in place of a space whose every reply was
		// of lost ticks: the shard rightly never knew of it.
		forgotten, overLost int
	)

	for i, p := range players {
		l := results[i].final

		require.Equal(t, last, l.tick(), "player %d did not get the last tick", i)

		// Read under the locks, assert after: a failed assertion runs the cleanups, and the
		// player's closeIdle takes p.mu.
		p.mu.Lock()
		epochs, backwards := append([]uint64(nil), p.epochs...), p.backwards

		told.kept += p.spaces.kept
		told.over += p.spaces.over

		// A token the player was told in place of its own, when the player had been answered from
		// a tick the journal kept, forgot a command that ran.
		for _, had := range p.spaces.overs {
			if had.kept(limits) {
				forgotten++
			} else {
				overLost++
			}
		}
		p.mu.Unlock()

		l.mu.Lock()
		gaps := l.mirror.Gaps()
		l.mu.Unlock()

		require.True(t, slices.IsSorted(epochs), "player %d was told the stream epochs %v", i, epochs)
		require.Equal(t, final.streamEpoch, epochs[len(epochs)-1], "player %d", i)

		for _, epoch := range epochs {
			require.Contains(t, want, epoch, "player %d was told a stream epoch no process had", i)
		}

		require.Zero(t, backwards, "player %d: a mirror was told an older stream epoch than it held", i)
		require.Zero(t, gaps, "player %d missed a frame after the last restart", i)
	}

	got := requireAnswered(t, players)
	commands, codes, kinds := got.commands, got.codes, got.kinds

	// The reference: the journal the run ended with, replayed here.
	check, beyond := newChecker(t, catalog, players, limits, last)

	replay := replayJournal(t, s, dir, check.visit)
	require.Equal(t, last, replay.last, "the journal ends at the tick the sessions ended at")
	require.Empty(t, check.samples, "the players have samples of ticks the journal does not")

	for i := range players {
		check.requireEnd(i, last, results[i].final.held())
	}

	// Nothing durable was lost: what each killed process left is still there, tick for tick. What
	// the sessions had seen of a process when it died the next process may not have had: frames go
	// out without waiting for the journal. Those kills are counted.
	var seenLost, ticksLost cardinal.TickNum

	for i, k := range died {
		seen := f.highest(k.epoch)

		if seen > k.next.tick {
			seenLost++
			ticksLost += seen - k.next.tick
		}

		if k.left == "" {
			continue
		}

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

		t.Logf("kill %d, %s: the sessions had seen tick %d; the journal had ticks 1 to %d; recovered from the "+
			"snapshot of tick %d by replaying %d ticks (last record run again: %t, torn bytes: %d, killed between "+
			"the last tick's abort and its marker: %t); stream epoch %d",
			i+1, k.where, seen, left.last, k.next.snapshot, k.next.replayed, k.next.rerun, k.next.tornBytes, open,
			k.next.streamEpoch)
	}

	j := judgeReplies(t, players, replay, limits)

	var reconnects, supersedes, unexpected, sessions int

	for i := range results {
		reconnects += results[i].reconnects
		supersedes += results[i].supersedes
		unexpected += results[i].unexpected
		sessions += results[i].sessions
	}

	t.Logf("%d kills %v; stopped at tick %d; %d commands, each answered once (%v), %d in reply batches; ran twice %v; "+
		"%d durable commands were answered from a tick that was lost, and %d replies a tick gave to durable commands "+
		"came in frames; %d lost acknowledgements of commands that are not durable, %d replies sent again from memory "+
		"in frames of lost ticks, %d replies of lost ticks to commands that ran later; %d kills lost ticks a session "+
		"had seen (%d ticks), and %d samples were of lost ticks; %d samples compared; %d sessions: %d reconnects, %d "+
		"supersedes, %d ended by a kill or by the shard",
		kills, where, last, commands, codes, got.batched, j.twice, j.durableLost, got.framed, j.lostAcks, j.fromMemory,
		j.lostRan, seenLost, ticksLost, beyond, check.compared, sessions, reconnects, supersedes, unexpected)
	t.Logf("a new stream epoch kept a client's sequence space %d times; a client was told another token %d times, "+
		"%d of them with a reply from a tick the journal kept to a command of the space it held, and %d with replies "+
		"from lost ticks only", told.kept, told.over, forgotten, overLost)
	t.Logf("commands sent %v", kinds)

	assert.Zero(t, j.twice["durable"], "durable commands ran twice")
	assert.Zero(t, j.twice["other"], "commands that are not durable ran twice")
	assert.Zero(t, j.durableLost, "durable commands were answered from a tick that was lost")
	assert.Zero(t, got.framed, "replies a tick gave to durable commands came in frames")
	assert.Zero(t, j.lostRan, "commands answered from a tick that was lost ran in a later one")
	assert.Zero(t, forgotten, "clients with a reply from a kept tick in their sequence space were told another token")
	assert.Positive(t, told.kept, "no sequence space was kept across a restart")
	assert.Positive(t, kinds["cast"], "no durable command was sent")

	assert.Greater(t, check.compared, clients*int(last)/int(sampleEvery)/2, "too few samples were compared")
	assert.Len(t, died, kills)

	// The binary's own replay of the journal that went through the kills: the binary that wrote
	// it, since another build is another simulation version, whose replay checks no tick.
	t.Log(requireSameReplay(t, armed(), s, dir, replay))

	// The shard's own binary is such a build. It checks no tick against the journal, and reaches
	// the same digest after every one.
	shard := measureReplay(t, native(), s, dir, replay)
	require.True(t, shard.equal, "%s", shard)
}

// judged is what the replies the players hold came to, against the journal the run ended with.
type judged struct {
	// durableLost counts the replies to durable commands that are of ticks that were lost.
	// lostAcks counts the replies to other commands that came in a frame of a lost tick and whose
	// command is in no tick the journal has: lost acknowledgements. fromMemory counts the ones
	// that came in such a frame and are the outcome the journal has for the command from a tick it
	// kept, sent again from memory, and lostRan the rest: commands answered from a lost tick that
	// ran again later. twice counts the commands that ran twice, by kind.
	durableLost, lostAcks, fromMemory, lostRan int
	twice                                      map[string]int
}

// judgeReplies checks that every command a client has a reply for is in the journal with that
// outcome, from a tick no later than the one the reply came in, unless the reply is of a tick
// that was lost with its process, and counts what it finds. limits says, for every stream epoch
// but the last, the last tick of it that the journal has.
//
// A reply to a durable command names the tick that answered it, and that tick must have been
// kept. A reply to another command is of the tick whose frame carried it. When that tick was
// lost, the reply is either a lost acknowledgement, and the command is then in no tick the
// journal has, or one the shard sent again from memory to a client that repeated the command,
// and it is then the outcome the journal has for the command from a tick it kept. A command that
// is in the journal twice ran twice: its client sent it again, and the shard did not know it.
func judgeReplies(t *testing.T, players []*player, replay *replayed, limits map[uint64]cardinal.TickNum) judged {
	t.Helper()

	out := judged{twice: map[string]int{}}

	for i, p := range players {
		for seq := uint64(1); seq <= p.seq; seq++ {
			got := p.answers[seq]
			ran := replay.ran[issued{sender: playerIdentity(i), seq: seq}]

			kind := "other"
			if p.durable[seq] {
				kind = "durable"
			}

			if len(ran) > 1 {
				out.twice[kind]++
			}

			if limit, limited := limits[got.at.epoch]; limited && got.at.tick > limit {
				kept := false
				for _, o := range ran {
					kept = kept || (o.tick <= limit && wireCode(o.code) == got.code)
				}

				switch {
				case p.durable[seq]:
					out.durableLost++
				case len(ran) == 0:
					out.lostAcks++
				case kept:
					out.fromMemory++
				default:
					out.lostRan++

					t.Logf("player %d: command %d was answered %v in a frame of tick %d of stream epoch %d, which was "+
						"lost (the journal kept that epoch's ticks to %d), and the journal has %v",
						i, seq, got.code, got.at.tick, got.at.epoch, limit, ran)
				}

				continue
			}

			found := false
			for _, o := range ran {
				found = found || (o.tick <= got.at.tick && wireCode(o.code) == got.code)
			}

			require.True(t, found, "player %d: command %d was answered %v at tick %d, and the journal has %v",
				i, seq, got.code, got.at.tick, ran)
		}
	}

	return out
}
