package hosttest_test

import (
	"os"
	"strconv"
	"testing"

	"github.com/stretchr/testify/require"
)

// envInt returns the number an environment variable holds, or fallback when it holds none.
func envInt(tb testing.TB, name string, fallback int) int {
	tb.Helper()

	text := os.Getenv(name)
	if text == "" {
		return fallback
	}

	n, err := strconv.Atoi(text)
	require.NoError(tb, err, name)

	return n
}

// TestSteadyExchange runs the two shards as two host processes that post to each other for at
// least 2,000 ticks each, with nothing going wrong, and checks the claim: every message is
// applied exactly once and in the order its sender posted it, both outboxes drain, and nothing is
// dead-lettered. It is the exchange of intershard's own TestTwoShardsExchange, in real hosts.
func TestSteadyExchange(t *testing.T) {
	ticks := uint64(envInt(t, "ISC_HOSTTEST_TICKS", 2000))

	w := newWorld(t, worldOptions{})

	for _, s := range w.shards() {
		w.launch(s, "")
	}

	for _, s := range w.shards() {
		w.await(s.name()+" to serve", s.serving)
		t.Logf("%s serves on %s, snapshots %s", s.name(), s.url, s.dir)
	}

	// Between none and three messages a tick, each way, and a player on each shard whose commands
	// post more: their inputs come before the link's in a tick.
	w.setRate(w.east, 0, 3)
	w.setRate(w.west, 0, 3)
	w.play()

	from := []uint64{w.east.status().Tick, w.west.status().Tick}

	w.await("both shards to exchange for the ticks asked", func() bool {
		return w.east.status().Tick >= from[0]+ticks && w.west.status().Tick >= from[1]+ticks
	})

	out := w.finish()

	for i, r := range []report{out.east, out.west} {
		s := w.shards()[i]
		other := []report{out.west, out.east}[i]

		require.GreaterOrEqual(t, r.Tick, ticks)
		// A tick posts one and a half messages on average.
		require.Greater(t, r.Ledger.Sent.Count, ticks,
			"%s posted too little for the exchange to mean anything", s.name())

		// One process each, and nothing went wrong: every message was published once, taken once and
		// acknowledged once, on both sides.
		link := r.Link
		require.Equal(t, r.Ledger.Sent.Count, link.Posted, s.name())
		require.Equal(t, link.Posted, link.Released, s.name())
		require.Equal(t, link.Posted, link.Published, s.name())
		require.Equal(t, link.Posted, link.AcksCommitted, s.name())
		require.Equal(t, other.Link.Published, link.Admitted, s.name())
		require.Equal(t, link.Admitted, link.Applied, s.name())

		// No message went twice, as far as the link is the cause. A machine that stands still for
		// longer than the link waits for the broker makes real repeats, and those are not failures:
		// a publish made again after an attempt failed, and deliveries to a reader that started
		// over. So the counts are held against their causes and not against zero.
		require.LessOrEqual(t, link.Republished, link.PublishErrors,
			"%s: the broker called a message a repeat that was published once", s.name())

		if link.Sessions == 1 {
			require.Zero(t, link.Duplicates, "%s: a message came twice in one session of the reader", s.name())
			require.Equal(t, link.Admitted, link.BrokerAcks, s.name())
		}

		if link.PublishErrors > 0 || link.Sessions > 1 {
			t.Logf("%s: the machine stalled: %d publishes failed and were made again, the reader had %d sessions",
				s.name(), link.PublishErrors, link.Sessions)
		}

		require.Positive(t, r.Ledger.Commands, "%s: no player's command ran", s.name())
		require.Positive(t, r.Mixed, "%s: the link's inputs never followed another input", s.name())

		t.Logf("%s: tick %d, posted %d, applied %d, %d player commands, "+
			"%d ticks with the link's inputs behind others; link %+v",
			s.name(), r.Tick, r.Ledger.Sent.Count, r.Ledger.applied(), r.Ledger.Commands, r.Mixed, link)
	}
}
