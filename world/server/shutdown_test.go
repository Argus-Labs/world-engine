package server_test

import (
	"context"
	"fmt"
	"math"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"connectrpc.com/connect"

	worldv2 "github.com/argus-labs/world-engine/proto/gen/go/worldengine/world/v2"
	"github.com/argus-labs/world-engine/proto/gen/go/worldengine/world/v2/worldv2connect"
	"github.com/argus-labs/world-engine/world/journal"
	"github.com/argus-labs/world-engine/world/server"
	"github.com/argus-labs/world-engine/world/session"
	"github.com/argus-labs/world-engine/world/sync"
)

// TestSlowDrainLeavesTheJournalItsBudget: a client that stops reading holds its session's last
// frames for as long as the shutdown lets it, which is the whole of the sessions' budget. The
// journal's close has a budget of its own all the same: the shard stops cleanly, and the last
// snapshot is written, so that the next start replays nothing. Clients that read the shard's
// goodbye and never answer it are let go well before the sessions are cut off.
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

	// The clients that never answer a goodbye join once the slow reader is stuck: the frames
	// counted above are its own.
	silent := make([]*silentSession, 3)
	for i := range silent {
		silent[i] = openSilent(t, r, fmt.Sprintf("silent-%d", i))
	}

	start := time.Now()
	stopped := r.stop()
	took := time.Since(start)

	close(release)

	t.Logf("the shutdown took %v", took)

	// The session held out until it was cut off, and the shutdown kept to its bound all the same.
	assert.GreaterOrEqual(t, took, server.SessionsDrain(opts))
	assert.LessOrEqual(t, took, timeout)

	// The clients that did not answer were told the shard is stopping, and were waited for no
	// longer than the teardown grace: none of them was still waiting when the sessions were cut
	// off. The slow reader's goodbye could not be written, or found the waits cut off.
	for _, c := range silent {
		assert.Equal(t, byeStopping, c.awaitGoodbye(t).GetReason(), "%s", c.name)
	}

	byes := r.host.Goodbyes()
	t.Logf("goodbyes: %s", byes)
	assert.Equal(t, uint64(len(silent)), byes.Unanswered, "goodbyes: %s", byes)
	assert.Equal(t, uint64(1), byes.Unwritten+byes.Cut, "goodbyes: %s", byes)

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

// TestAShutdownWaitsBrieflyForClientsThatDoNotAnswer: a client that reads the shard's goodbye and
// does not close its half of the stream is waited for no longer than the teardown grace when the
// shard is stopping. It is told to come back, which is what a client that missed the goodbye does
// too, so a longer wait would only delay the stop: with the default bound the shutdown is over
// well before Options.GoodbyeWait.
func TestAShutdownWaitsBrieflyForClientsThatDoNotAnswer(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	mods := game(1)

	opts := options(t, dir, mods)
	opts.ShutdownTimeout = server.DefaultShutdownTimeout

	r := serve(t, opts, mods)

	silent := make([]*silentSession, 3)
	for i := range silent {
		silent[i] = openSilent(t, r, fmt.Sprintf("silent-%d", i))
	}

	start := time.Now()
	stopped := r.stop()
	took := time.Since(start)

	t.Logf("the shutdown took %v; goodbyes: %s", took, r.host.Goodbyes())

	for _, c := range silent {
		assert.Equal(t, byeStopping, c.awaitGoodbye(t).GetReason(), "%s", c.name)
	}

	assert.Less(t, took, session.DefaultGoodbyeWait, "the shutdown waited out the goodbye wait")
	assert.Equal(t, uint64(len(silent)), r.host.Goodbyes().Unanswered, "goodbyes: %s", r.host.Goodbyes())

	next := boot(t, options(t, dir, mods), mods)
	rec := next.host.Recovery()
	require.NoError(t, next.host.Close())

	assert.Equal(t, rec.Tick, rec.Snapshot, "the last snapshot was not written")
	assert.Zero(t, rec.Replayed)

	require.NoError(t, stopped, "the shard did not stop cleanly")
}

// byeStopping is the reason of the goodbye a stopping shard says.
const byeStopping = worldv2.GoodbyeReason_GOODBYE_REASON_STOPPING

// silentSession is a client that opens a session, reads everything the shard sends, and never
// closes its half of the stream, not even after the shard's goodbye.
type silentSession struct {
	name    string
	goodbye chan *worldv2.Goodbye
}

// openSilent opens a silent session as the named identity and waits for its baseline.
func openSilent(t *testing.T, r *running, name string) *silentSession {
	t.Helper()

	httpClient, closeIdle := session.NewH2CClient()
	t.Cleanup(closeIdle)

	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)

	stream := worldv2connect.NewSessionServiceClient(httpClient, r.url).Open(ctx)
	stream.RequestHeader().Set(session.DevPlayerIDHeader, name)

	hello := sync.NewMirror(r.host.Catalog()).Hello()
	require.NoError(t, stream.Send(&worldv2.ClientMessage{Kind: &worldv2.ClientMessage_Hello{Hello: hello}}))

	c := &silentSession{name: name, goodbye: make(chan *worldv2.Goodbye, 1)}
	live := make(chan struct{})

	go func() {
		for received := 0; ; received++ {
			msg, err := stream.Receive()
			if err != nil {
				return
			}

			// The hello, and then the baseline.
			if received == 1 {
				close(live)
			}

			if goodbye := msg.GetGoodbye(); goodbye != nil {
				c.goodbye <- goodbye
			}
		}
	}()

	select {
	case <-live:
	case <-time.After(30 * time.Second):
		require.FailNow(t, "the silent session never went live", name)
	}

	return c
}

// awaitGoodbye returns the goodbye the session read.
func (c *silentSession) awaitGoodbye(t *testing.T) *worldv2.Goodbye {
	t.Helper()

	select {
	case goodbye := <-c.goodbye:
		c.goodbye <- goodbye

		return goodbye
	case <-time.After(30 * time.Second):
		require.FailNow(t, "the shard said no goodbye", c.name)

		return nil
	}
}

// TestShortShutdownTimeoutClampsTeardownAndFinishesCleanly: when ShutdownTimeout is smaller than
// Sessions.TeardownGrace, even a session stuck in a flow-controlled write is forced closed under the
// clamped teardown grace so shutdown finishes cleanly well under TeardownGrace.
func TestShortShutdownTimeoutClampsTeardownAndFinishesCleanly(t *testing.T) {
	t.Parallel()

	mods := game(1)
	opts := options(t, t.TempDir(), mods)
	opts.Debug = true
	opts.ShutdownTimeout = 900 * time.Millisecond
	opts.Sessions.TeardownGrace = 5 * time.Second
	opts.SnapshotEvery = math.MaxUint32
	opts.Sync = journal.SyncNone
	opts.Sessions.LagLimit = time.Hour
	opts.Sessions.QueueBytes = 1 << 30

	assert.Zero(t, server.SessionsDrain(opts), "clamped teardown leaves zero pre-cutoff drain")

	r := serve(t, opts, mods)

	p := newPlayer(t, 0, r.url, r.host.Catalog())
	p.window = 1 << 10

	t.Cleanup(p.closeIdle)

	// Stop reading once the session is live so its server-side writer stalls on HTTP/2 flow control.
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

	queued := r.host.SessionStats().FrameBytes

	for range 200 {
		p.hit(l)
	}

	require.Eventually(t, func() bool {
		return r.host.SessionStats().FrameBytes-queued > 16<<10
	}, 30*time.Second, time.Millisecond)

	start := time.Now()
	stopped := r.stop()
	took := time.Since(start)

	close(release)

	t.Logf("short shutdown with stuck writer took %v (ShutdownTimeout=%v, TeardownGrace=%v)",
		took.Round(time.Millisecond), opts.ShutdownTimeout, opts.Sessions.TeardownGrace)

	require.NoError(t, stopped)
	assert.Less(t, took, 2*time.Second, "shutdown must enforce clamped teardown grace, not raw TeardownGrace")
}

// TestNormalOpKeepsConfiguredTeardownGraceUnderShortShutdownTimeout verifies that clamping
// teardown grace for a short ShutdownTimeout only applies during shutdown: during normal
// operation, a superseded session whose writer is blocked still gets the full configured
// Sessions.TeardownGrace so a client resuming inside it receives CodeAborted ("superseded")
// rather than an HTTP/2 stream reset.
func TestNormalOpKeepsConfiguredTeardownGraceUnderShortShutdownTimeout(t *testing.T) {
	t.Parallel()

	mods := game(1)
	opts := options(t, t.TempDir(), mods)
	opts.ShutdownTimeout = 900 * time.Millisecond
	opts.Sessions.TeardownGrace = 5 * time.Second
	opts.SnapshotEvery = math.MaxUint32
	opts.Sync = journal.SyncNone
	opts.Sessions.LagLimit = time.Hour
	opts.Sessions.QueueBytes = 1 << 30

	r := serve(t, opts, mods)

	p := newPlayer(t, 0, r.url, r.host.Catalog())
	p.window = 1 << 10

	t.Cleanup(p.closeIdle)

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

	old, err := p.open(nil)
	require.NoError(t, err)

	select {
	case <-parked:
	case <-time.After(30 * time.Second):
		require.FailNow(t, "the session never went live")
	}

	queued := r.host.SessionStats().FrameBytes

	for range 200 {
		p.hit(old)
	}

	require.Eventually(t, func() bool {
		return r.host.SessionStats().FrameBytes-queued > 16<<10
	}, 30*time.Second, time.Millisecond)

	// Open a replacement session for the same identity while the first session's writer is blocked.
	before := r.host.SessionStats().Superseded
	p.window = 0

	second, err := p.open(nil)
	require.NoError(t, err)

	defer second.close()

	require.Eventually(t, func() bool {
		return r.host.SessionStats().Superseded > before
	}, 30*time.Second, time.Millisecond)

	// Resume reading after 1.5s: well past ShutdownTimeout (900ms) and its 300ms shutdown clamp,
	// but well inside the configured Sessions.TeardownGrace (5s).
	time.Sleep(1500 * time.Millisecond)
	close(release)

	ended := old.ended()
	require.Error(t, ended)
	assert.Equal(t, connect.CodeAborted, connect.CodeOf(ended), "unexpected end error: %v", ended)
	assert.ErrorContains(t, ended, "superseded")
}
