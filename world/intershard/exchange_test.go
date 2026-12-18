package intershard_test

import (
	"math/rand/v2"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/world"
	"github.com/argus-labs/world-engine/world/intershard"
)

// TestTwoShardsExchange is exit criterion 1: two shards, each with its own snapshot store and
// link, post to each other under a seeded schedule for 2,000 ticks each. Every message is applied
// exactly once and in the order its sender posted it, and both outboxes drain.
func TestTwoShardsExchange(t *testing.T) {
	t.Parallel()

	const ticks = 2000

	b := startBroker(t)
	js := b.admin(t)

	east := newNode(t, b, "world.east", mail{}).start()
	west := newNode(t, b, "world.west", mail{west: true}).start()

	r := rand.New(rand.NewPCG(10, 2026))
	nonce := uint64(1)

	post := func(from, to *node) []world.InputItem {
		// About one tick in three posts, one to three messages at a time.
		if r.IntN(3) != 0 {
			return nil
		}

		count := 1 + r.Uint32N(3)
		in := from.send(to, count, nonce)
		nonce += uint64(count)

		return []world.InputItem{in}
	}

	for range ticks {
		east.step(post(east, west)...)
		west.step(post(west, east)...)

		// Pacing only: it lets messages flow while the ticks run, so that the run mixes posts,
		// acknowledgements and arrivals in the same ticks. Nothing below depends on it.
		time.Sleep(50 * time.Microsecond)
	}

	pump(t, func() bool { return settled(t, js, east, west) && settled(t, js, west, east) },
		"both directions to drain", east, west)

	requireCorrespondence(t, east, west)
	requireCorrespondence(t, west, east)

	require.Greater(t, east.sentTo(west).Count, uint64(ticks/3))
	require.Greater(t, west.sentTo(east).Count, uint64(ticks/3))
	require.GreaterOrEqual(t, east.shard.TickNum(), world.TickNum(ticks))

	for _, n := range []*node{east, west} {
		stats := n.link.Stats()

		require.Zero(t, n.outbox(), "%s: the outbox holds messages", n.addr)
		require.Zero(t, stats.OutboxDepth)
		require.Zero(t, stats.OutboxOldest)
		require.Zero(t, stats.DeadLetters)
		require.Zero(t, stats.RepliesNotOK)
		require.Equal(t, stats.Posted, stats.Published)
		require.Equal(t, stats.Posted, stats.AcksCommitted)
		require.Equal(t, stats.Admitted, stats.Applied)

		t.Logf("%s: %+v", n.addr, stats)
	}

	// The marks are the IDs of the last messages taken.
	inbox := readVar[intershard.Inbox](t, west.shard, "isc.Inbox")

	mark, ok := inbox.Marks[markKey(east.addr, east.history)]
	require.True(t, ok)
	require.Equal(t, east.streamEpoch, mark.Epoch)
	require.NotZero(t, mark.Tick)

	east.stop()
	west.stop()
}
