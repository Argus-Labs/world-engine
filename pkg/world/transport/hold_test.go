package transport_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/pkg/world"
	"github.com/argus-labs/world-engine/pkg/world/transport"
)

func TestFramesDoNotWaitForTheJournal(t *testing.T) {
	t.Parallel()

	h := newHarness(t, nil)

	first := h.open("alice", h.fresh()).join()
	base := h.tick()
	first.awaitTick(base)

	first.put(1, 5)
	awaitStats(t, h, func(s transport.Stats) bool { return s.Admitted == 1 })

	ran := h.tick()
	first.awaitTick(ran)
	requireReply(t, first, 1, codeOK)

	h.blast(1, 100)

	last := h.tick()
	first.awaitTick(last)
	assert.Equal(t, []uint64{1}, first.blobNumbers())

	// A session that opens now has its baseline taken at a tick the journal does not have either.
	second := h.open("bob", h.fresh()).join()
	assert.Equal(t, last, second.tickNow())

	next := h.tick()
	first.awaitTick(next)
	second.awaitTick(next)

	first.with(func() { assert.Zero(t, first.mirror.Gaps(), "no frame was left out") })
	assert.Equal(t, []uint32{1}, h.runs(5))
}

func TestPublishNeedsTheRepliesOfItsTick(t *testing.T) {
	t.Parallel()

	h := newHarness(t, nil)
	h.tick()

	h.mu.Lock()
	defer h.mu.Unlock()

	h.srv.Poll()

	inputs := h.srv.Inputs(nil)

	res, err := h.shard.Tick(world.TickInput{Inputs: inputs})
	require.NoError(t, err)

	frames, err := h.builder.Build(res)
	require.NoError(t, err)

	require.PanicsWithValue(t, "transport: Publish of tick 2 before Committed took its replies", func() {
		h.srv.Publish(res.Tick, frames)
	})

	framed := h.srv.Committed(res.Tick, res.Replies[:len(inputs)])
	assert.Len(t, framed, len(inputs), "every reply is for the frames")

	require.Panics(t, func() { h.srv.Publish(res.Tick+1, frames) }, "the replies of another tick")
	require.NotPanics(t, func() { h.srv.Publish(res.Tick, frames) })
}
