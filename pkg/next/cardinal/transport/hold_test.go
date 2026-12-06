package transport_test

import (
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/pkg/next/cardinal"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/transport"
)

// held returns how many messages the server holds for ticks that are not durable, and their bytes.
func (h *harness) held() (int, int) {
	h.mu.Lock()
	defer h.mu.Unlock()

	return h.srv.Held()
}

// TestFramesWaitForTheJournal: a session is sent nothing of a tick the journal does not have:
// not the tick's state, not its events, not the reply to a command that ran in it, and not a
// baseline that was taken at it. When the journal says how far it has got, what was held up to
// there goes out in the order it was made, and nothing after it.
func TestFramesWaitForTheJournal(t *testing.T) {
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
	h.blast(1, 100)
	h.tick()

	last := h.tick()

	// A session that opens now has its baseline taken at a tick the journal does not have either.
	second := h.open("bob", h.fresh())
	awaitStats(t, h, func(s transport.Stats) bool { return s.Opened == 2 })

	messages, bytes := h.held()
	assert.GreaterOrEqual(t, messages, 4, "three frames of the first session and the baseline of the second")
	assert.Positive(t, bytes)

	nothingNew := func(after cardinal.TickNum) {
		require.Never(t, func() bool { return first.tickNow() > after || second.ready() },
			100*time.Millisecond, 5*time.Millisecond, "a session was sent a tick the journal does not have")
	}

	nothingNew(base)
	requireReply(t, first, 1)
	assert.Empty(t, first.blobNumbers())
	assert.Equal(t, []uint32{1}, h.runs(5), "the tick loop did not wait: the command ran")

	// The journal gets to the tick the command ran in.
	h.durable(ran)
	first.awaitTick(ran)
	requireReply(t, first, 1, codeOK)
	nothingNew(ran)
	assert.Empty(t, first.blobNumbers())

	// And to the last tick: the rest goes out, the second session's baseline with it.
	h.durable(last)
	first.awaitTick(last)
	second.awaitTick(last)
	assert.Equal(t, []uint64{1}, first.blobNumbers())

	first.with(func() { assert.Zero(t, first.mirror.Gaps(), "no frame was left out") })

	messages, bytes = h.held()
	assert.Zero(t, messages)
	assert.Zero(t, bytes)

	// A watermark that is told again, or an older one, lets nothing go and takes nothing back.
	h.durable(ran)

	// The journal keeps up again: a tick's frames go out with the tick.
	h.behind.Store(false)

	next := h.tick()
	first.awaitTick(next)
	second.awaitTick(next)
}

// TestHeldFramesAreBounded: the tick loop does not wait for a journal that is behind, and does
// not keep what the shard produces for its sessions without limit either. When the frames it
// holds reach Options.HeldBytes, the sessions they are for are ended, told that the shard is
// unavailable, and the frames are dropped. The commands those frames answered are not lost: a
// client that comes back is answered from memory, and nothing runs twice.
func TestHeldFramesAreBounded(t *testing.T) {
	t.Parallel()

	const (
		bound = 64 << 10
		blast = 8 << 10
	)

	h := newHarness(t, func(o *transport.Options) { o.HeldBytes = bound })

	first := h.open("alice", h.fresh()).join()
	other := h.open("bob", h.fresh()).join()

	base := h.tick()
	first.awaitTick(base)
	other.awaitTick(base)

	h.behind.Store(true)

	first.put(1, 5)
	awaitStats(t, h, func(s transport.Stats) bool { return s.Admitted == 1 })
	h.tick()

	// Every tick has eight kibibytes for everyone, and the journal makes none of them durable.
	// The bound is checked before a tick's frames are held, so what is held is never more than
	// the bound and one tick.
	most := 0

	for n := range 3 * bound / blast {
		h.blast(uint64(n), blast)
		h.tick()

		_, bytes := h.held()
		most = max(most, bytes)
	}

	assert.Less(t, most, bound+2*blast, "the held frames went past their bound")
	assert.Greater(t, most, bound/2, "the test never got near the bound")

	// Both sessions had frames among the ones that were dropped: both are over, as stalled.
	for _, c := range []*client{first, other} {
		err := c.ended()
		requireCode(t, connect.CodeUnavailable, err)
		require.ErrorContains(t, err, "stalled")
	}

	awaitStats(t, h, func(s transport.Stats) bool { return s.Stalled == 2 && s.Closed == 2 })
	assert.Equal(t, base, first.tickNow(), "nothing of the ticks the journal did not have was sent")
	requireReply(t, first, 1)

	// With no session there is nothing to hold, however long the journal stays behind.
	h.tick()

	last := h.tick()

	messages, _ := h.held()
	assert.Zero(t, messages)

	// The journal catches up. The client comes back in the sequence space it had, sends its
	// command again and is answered from memory.
	h.durable(last)
	h.behind.Store(false)

	back := h.open("alice", first.again()).join()
	assert.Equal(t, first.token(), back.token())

	back.put(1, 5)
	awaitStats(t, h, func(s transport.Stats) bool { return s.Replayed == 1 })
	back.awaitTick(h.tick())

	requireReply(t, back, 1, codeOK)
	assert.Equal(t, []uint32{1}, h.runs(5))
}

// TestSessionOpenedWhileTheJournalIsStalledIsBoundedToo: clients that keep coming back while the
// journal makes nothing durable are each owed a baseline, and those are held like frames and
// count against the same bound.
func TestSessionOpenedWhileTheJournalIsStalledIsBoundedToo(t *testing.T) {
	t.Parallel()

	const bound = 4 << 10

	h := newHarness(t, func(o *transport.Options) { o.HeldBytes = bound })
	h.tick()
	h.behind.Store(true)
	h.tick()

	// Each session is one more baseline and, with every tick, one more frame.
	var all []*client

	for n := range 200 {
		c := h.open(string(rune('a'+n%26))+string(rune('a'+n/26)), h.fresh())
		all = append(all, c)

		h.tick()

		_, bytes := h.held()
		require.Less(t, bytes, 2*bound+bound/2, "the held messages went past their bound")

		if h.srv.Stats().Stalled > 0 {
			break
		}
	}

	require.Positive(t, h.srv.Stats().Stalled, "two hundred sessions never filled four kibibytes")

	stalled := 0

	for _, c := range all {
		if c.ready() {
			require.Fail(t, "a session got a baseline of a tick the journal does not have")
		}

		select {
		case <-c.done:
			requireCode(t, connect.CodeUnavailable, c.ended())

			stalled++
		case <-time.After(10 * time.Millisecond):
		}
	}

	assert.Positive(t, stalled)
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

	h.srv.Committed(res.Tick, res.Replies[:len(inputs)])

	require.Panics(t, func() { h.srv.Publish(res.Tick+1, frames) }, "the replies of another tick")
	require.NotPanics(t, func() { h.srv.Publish(res.Tick, frames) })

	h.srv.Release(res.Tick)
}
