package hosttest_test

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// TestTheGamesOutboxLimitsReachItsShard runs a shard process whose environment sets the largest
// message, CARDINAL_OUTBOX_MESSAGE_BYTES, below the size of every letter the game posts. The game's
// Configure (limitOutbox) gives the host isc.Sizer, which measures a letter as the link would
// publish it, so Post.To refuses every one in the tick that posts it: nothing is posted, nothing
// waits in the outbox, and the shard goes on. Its replay, under the same environment and the same
// Configure, checks every tick: the limits are in the config hash both sides compute (review F12).
func TestTheGamesOutboxLimitsReachItsShard(t *testing.T) {
	const ticks = 50

	w := newWorld(t, worldOptions{env: []string{"CARDINAL_OUTBOX_MESSAGE_BYTES=64"}, refusals: true})

	w.start(w.east)
	w.setRate(w.east, 1, 1)

	from := w.east.status().Tick

	w.await("east to try to post for a while", func() bool {
		r := w.east.status()

		return r.Tick >= from+ticks && r.Ledger.Refused >= ticks
	})

	last := w.stop(w.east)

	require.Zero(t, last.Ledger.Sent.Count, "a letter passed the limit")
	require.Zero(t, last.Outbox)
	require.Zero(t, last.Link.Posted)
	require.Positive(t, last.Ledger.Refused)

	t.Logf("%s refused %d letters; %s", w.east.name(), last.Ledger.Refused, w.replay(w.east))
}
