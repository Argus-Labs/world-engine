package host_test

import (
	"math"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/pkg/next/cardinal/host"
)

// TestSlowDrainLeavesTheJournalItsBudget: a client that stops reading holds its session's last
// frames for as long as the shutdown lets it, which is the whole of the sessions' budget. The
// journal's close has a budget of its own all the same: the shard stops cleanly, and the last
// snapshot is written, so that the next start replays nothing.
func TestSlowDrainLeavesTheJournalItsBudget(t *testing.T) {
	t.Parallel()

	const timeout = 9 * time.Second

	dir := t.TempDir()
	mods := game(1)

	opts := options(t, dir, mods)
	opts.ShutdownTimeout = timeout
	// The only snapshots are the first one and the shutdown's, so no other can pass for the last.
	opts.SnapshotEvery = math.MaxUint32
	// Neither the lag policy nor the queue's bound ends the session: only the shutdown does.
	opts.Sessions.LagLimit = time.Hour
	opts.Sessions.QueueBytes = 1 << 30

	r := serve(t, opts, mods)

	p := newPlayer(t, 0, r.url, r.host.Catalog())
	p.window = 1 << 10

	t.Cleanup(p.closeIdle)

	// The client stops reading once its session is live: its reader waits here, between two
	// messages, until the shard has stopped.
	parked, release := make(chan struct{}), make(chan struct{})
	p.eachMessage = func(l *stream) {
		select {
		case <-parked:
		default:
			if l.live() {
				close(parked)
				<-release
			}
		}
	}

	l, err := p.open(nil)
	require.NoError(t, err)

	select {
	case <-parked:
	case <-time.After(30 * time.Second):
		require.FailNow(t, "the session never went live")
	}

	// The replies to the client's commands, and the damage they do, fill its stream until the
	// session's writer is stuck in a write: the client's window and the server's buffer hold a few
	// KiB of it.
	queued := r.host.SessionStats().FrameBytes

	for range 200 {
		p.hit(l)
	}

	require.Eventually(t, func() bool {
		return r.host.SessionStats().FrameBytes-queued > 16<<10
	}, 30*time.Second, time.Millisecond)

	require.Zero(t, r.host.SessionStats().Lagged)
	require.True(t, l.open())

	start := time.Now()
	stopped := r.stop()
	took := time.Since(start)

	close(release)

	t.Logf("the shutdown took %v", took)

	// The session held out until it was cut off, and the shutdown kept to its bound all the same.
	assert.GreaterOrEqual(t, took, host.SessionsDrain(opts))
	assert.LessOrEqual(t, took, timeout)

	// The next start finds the shutdown's snapshot at the last tick, and nothing to replay.
	next := boot(t, options(t, dir, mods), mods)
	rec := next.host.Recovery()
	require.NoError(t, next.host.Close())

	t.Logf("recovery: snapshot %d, tick %d, replayed %d", rec.Snapshot, rec.Tick, rec.Replayed)
	assert.Positive(t, rec.Tick)
	assert.Equal(t, rec.Tick, rec.Snapshot, "the last snapshot was not written")
	assert.Zero(t, rec.Replayed)

	require.NoError(t, stopped, "the shard did not stop cleanly")
}
