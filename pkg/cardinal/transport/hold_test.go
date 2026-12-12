package transport_test

import (
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/pkg/cardinal"
	"github.com/argus-labs/world-engine/pkg/cardinal/replica"
	"github.com/argus-labs/world-engine/pkg/cardinal/transport"
)

// held returns how many reply batches the server holds for ticks that are not durable, and their
// bytes.
func (h *harness) held() (int, int) {
	h.mu.Lock()
	defer h.mu.Unlock()

	return h.srv.Held()
}

// requireNoReply checks that a session is sent no reply to a command for a while, with the tick
// loop looking at what arrived meanwhile.
func requireNoReply(t *testing.T, c *client, seq uint64, why string) {
	t.Helper()

	require.Never(t, func() bool {
		c.h.poll()

		return len(c.repliesTo(seq)) > 0
	}, 100*time.Millisecond, 5*time.Millisecond, why)
}

// awaitReply waits for the one reply a session is sent to a command, and returns it.
func awaitReply(t *testing.T, c *client, seq uint64) replica.Reply {
	t.Helper()

	require.Eventually(t, func() bool {
		c.h.poll()

		return len(c.repliesTo(seq)) > 0
	}, 10*time.Second, time.Millisecond, "stream %s got no reply to command %d", c.id, seq)

	replies := c.repliesTo(seq)
	require.Len(t, replies, 1, "replies to command %d", seq)

	return replies[0]
}

// TestFramesDoNotWaitForTheJournal: a session is sent a tick when the tick has run, whether or
// not the journal has it: its state, its events, the replies to the commands that are not
// durable, and a baseline that was taken at it. Nothing of that is held. What a restart can take
// back, a client may therefore hold: everything but the reply to a durable command.
func TestFramesDoNotWaitForTheJournal(t *testing.T) {
	t.Parallel()

	h := newHarness(t, nil)

	first := h.open("alice", h.fresh()).join()
	base := h.tick()
	first.awaitTick(base)

	// The journal falls behind: the shard ticks on, and the test says what is durable.
	h.behind.Store(true)

	first.put(1, 5)
	awaitStats(t, h, func(s transport.Stats) bool { return s.Admitted == 1 })

	ran := h.tick()
	first.awaitTick(ran)
	requireReply(t, first, 1, codeOK)
	assert.Zero(t, first.repliesTo(1)[0].Tick, "the reply came in the frame of its tick")

	h.blast(1, 100)

	last := h.tick()
	first.awaitTick(last)
	assert.Equal(t, []uint64{1}, first.blobNumbers())

	// A session that opens now has its baseline taken at a tick the journal does not have either.
	second := h.open("bob", h.fresh()).join()
	assert.Equal(t, last, second.tickNow())

	messages, bytes := h.held()
	assert.Zero(t, messages, "nothing but the reply to a durable command waits for the journal")
	assert.Zero(t, bytes)

	// The journal catching up changes nothing for them.
	h.durable(last)

	next := h.tick()
	first.awaitTick(next)
	second.awaitTick(next)

	first.with(func() { assert.Zero(t, first.mirror.Gaps(), "no frame was left out") })
	assert.Equal(t, []uint32{1}, h.runs(5))
	assert.Zero(t, h.srv.Stats().RepliesHeld)
}

// TestHeldRepliesAreBounded: the tick loop does not wait for a journal that is behind, and does
// not keep the replies it holds for it without limit either. When they reach Options.HeldBytes,
// the sessions that have a reply waiting are ended, told that the shard is unavailable, and what
// was held is dropped. A session that has none is not touched: it goes on receiving frames. The
// commands those replies answered are not lost: a client that comes back sends them again and is
// answered from memory, and nothing runs twice.
func TestHeldRepliesAreBounded(t *testing.T) {
	t.Parallel()

	const bound = 2 << 10

	h := newHarness(t, func(o *transport.Options) { o.HeldBytes = bound })

	buyer := h.open("alice", h.fresh()).join()
	other := h.open("bob", h.fresh()).join()

	base := h.tick()
	buyer.awaitTick(base)
	other.awaitTick(base)

	h.behind.Store(true)

	// The other session sends a command that is not durable: nothing of its waits.
	other.put(1, 5)
	awaitStats(t, h, func(s transport.Stats) bool { return s.Admitted == 1 })

	// A durable command a tick, and the journal makes none of the ticks durable. The bound is
	// checked before a tick's replies are held, so what is held is never more than the bound and
	// one batch.
	var (
		sent uint64
		most int
	)

	for sent < 200 && h.srv.Stats().Stalled == 0 {
		sent++
		buyer.buy(sent, 100+int64(sent))
		awaitStats(t, h, func(s transport.Stats) bool { return s.Admitted == 1+sent })
		h.tick()

		_, bytes := h.held()
		most = max(most, bytes)
	}

	assert.Less(t, most, bound+256, "the held replies went past their bound")
	assert.Greater(t, most, bound/2, "the test never got near the bound")

	// The session with replies among the ones that were dropped is over, as stalled. It was sent
	// none of them.
	err := buyer.ended()
	requireCode(t, connect.CodeUnavailable, err)
	require.ErrorContains(t, err, "stalled")

	awaitStats(t, h, func(s transport.Stats) bool { return s.Stalled == 1 && s.Closed == 1 })

	for seq := uint64(1); seq <= sent; seq++ {
		requireReply(t, buyer, seq)
	}

	messages, _ := h.held()
	assert.Zero(t, messages, "what was held is dropped, and nothing is held for a session that has ended")

	// The session that had nothing waiting was not touched.
	last := h.tick()
	other.awaitTick(last)
	assert.True(t, other.open())
	requireReply(t, other, 1, codeOK)
	assert.Equal(t, uint64(1), h.srv.Stats().Stalled)

	// The journal catches up. The client comes back in the sequence space it had, sends its
	// commands again and is answered from memory, each reply as of the tick that first gave it.
	h.durable(last)
	h.behind.Store(false)

	back := h.open("alice", buyer.again()).join()
	assert.Equal(t, buyer.token(), back.token())

	values := make([]int64, 0, sent)

	for seq := uint64(1); seq <= sent; seq++ {
		back.buy(seq, 100+int64(seq))

		values = append(values, 100+int64(seq))
	}

	awaitStats(t, h, func(s transport.Stats) bool { return s.Replayed == sent })

	for seq := uint64(1); seq <= sent; seq++ {
		reply := awaitReply(t, back, seq)
		assert.Equal(t, codeOK, reply.Code, "command %d", seq)
		assert.Equal(t, base+cardinal.TickNum(seq), reply.Tick, "command %d", seq)
	}

	for i, runs := range h.runs(values...) {
		assert.Equal(t, uint32(1), runs, "command %d", i+1)
	}

	// Each reply was held when its tick ran, but for the one that found the bound reached, and
	// none of those was let go. What was asked for again was of ticks that were durable by then,
	// and waited for nothing: many of them at once do not fill the bound.
	stats := h.srv.Stats()
	assert.Equal(t, sent-1, stats.RepliesHeld)
	assert.Zero(t, stats.RepliesReleased)
	assert.Equal(t, uint64(1), stats.Stalled)
	assert.True(t, back.open())
}

// TestSessionOpenedWhileTheJournalIsStalledGetsItsBaseline: clients that open sessions while the
// journal makes nothing durable are each given a baseline and frames at once. Nothing of theirs
// is held, so however many come, none is ended for the journal's sake.
func TestSessionOpenedWhileTheJournalIsStalledGetsItsBaseline(t *testing.T) {
	t.Parallel()

	const bound = 4 << 10

	h := newHarness(t, func(o *transport.Options) { o.HeldBytes = bound })
	h.tick()
	h.behind.Store(true)
	h.tick()

	var all []*client

	for n := range 60 {
		all = append(all, h.open(string(rune('a'+n%26))+string(rune('a'+n/26)), h.fresh()).join())

		h.tick()

		messages, bytes := h.held()
		require.Zero(t, messages)
		require.Zero(t, bytes)
	}

	last := h.tick()

	for _, c := range all {
		c.awaitTick(last)
	}

	assert.Zero(t, h.srv.Stats().Stalled)
}

// TestPublishNeedsTheRepliesOfItsTick: the frames of a tick carry its replies under the numbers
// the clients gave their commands, which Committed puts there. A tick loop that publishes a tick
// whose replies it has not handed over is stopped where it stands, so that the mistake is found
// by the first test that runs it and not by a client that waits for a reply for ever.
func TestPublishNeedsTheRepliesOfItsTick(t *testing.T) {
	t.Parallel()

	h := newHarness(t, nil)
	h.tick()

	h.mu.Lock()
	defer h.mu.Unlock()

	h.srv.Poll()

	inputs := h.srv.Inputs(nil)

	res, err := h.shard.Tick(cardinal.TickInput{Inputs: inputs})
	require.NoError(t, err)

	frames, err := h.builder.Build(res)
	require.NoError(t, err)

	require.PanicsWithValue(t, "transport: Publish of tick 2 before Committed took its replies", func() {
		h.srv.Publish(res.Tick, frames)
	})

	framed := h.srv.Committed(res.Tick, res.Replies[:len(inputs)])
	assert.Len(t, framed, len(inputs), "no command of the tick is durable: every reply is for the frames")

	require.Panics(t, func() { h.srv.Publish(res.Tick+1, frames) }, "the replies of another tick")
	require.NotPanics(t, func() { h.srv.Publish(res.Tick, frames) })

	h.srv.Release(res.Tick)
}
