package hosttest_test

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// TestTheGamesOutboxLimitsReachItsShard runs a shard process whose environment sets the largest
// message, WORLD_OUTBOX_MESSAGE_BYTES, below the wire-encoded size of every letter the game posts.
// PostDurable refuses every one in the tick that posts it: nothing is posted, nothing waits in the
// outbox, and the shard goes on.
func TestTheGamesOutboxLimitsReachItsShard(t *testing.T) {
	const ticks = 50

	w := newWorld(t, worldOptions{env: []string{"WORLD_OUTBOX_MESSAGE_BYTES=4"}, refusals: true})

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

	t.Logf("%s refused %d letters", w.east.name(), last.Ledger.Refused)
}
