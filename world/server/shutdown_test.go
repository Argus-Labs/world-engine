package server_test

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	worldv3 "github.com/argus-labs/world-engine/proto/gen/go/worldengine/world/v3"
	"github.com/argus-labs/world-engine/proto/gen/go/worldengine/world/v3/worldv3connect"
	"github.com/argus-labs/world-engine/world"
	"github.com/argus-labs/world-engine/world/server"
	"github.com/argus-labs/world-engine/world/session"
	worldsync "github.com/argus-labs/world-engine/world/sync"
)

// TestGracefulShutdownOrder verifies the exact RFC §2.6 graceful shutdown sequence:
//  1. Sessions receive GOODBYE_REASON_STOPPING and close.
//  2. Final snapshot is synchronously encoded & fsynced to disk.
//  3. Link.Durable(finalTick) and Link.Flush(flushCtx) run.
//  4. Link.Close(closeCtx) runs, then Game.Close() runs.
func TestGracefulShutdownOrder(t *testing.T) {
	t.Parallel()

	var (
		mu     sync.Mutex
		events []string
	)

	record := func(e string) {
		mu.Lock()

		events = append(events, e)
		mu.Unlock()
	}

	dir := t.TempDir()
	factory := game(1, func(c *gameConfig) {
		c.onClose = func() { record("game.close") }
	})

	var (
		finalSnapTick world.TickNum
		durableAt     world.TickNum
	)

	link := &recordingLink{}
	link.onFlush = func() { record("link.flush") }
	link.onClose = func(*world.World) { record("link.close") }

	// Wrap link so we can also record Durable calls once shutdown begins.
	wrapped := &orderLink{
		recordingLink: link,
		record:        record,
		onDurable:     func(tick world.TickNum) { durableAt = tick },
	}

	opts := options(t, dir, factory)
	opts.SnapshotRate = 0 // Only the shutdown snapshot is written.
	opts.Links = []server.Link{wrapped}
	opts.BeforeSnapshotWrite = func(tick world.TickNum, _ []byte) error {
		finalSnapTick = tick

		record("snapshot.write")

		return nil
	}

	r := serve(t, opts, factory)

	p := newPlayer(t, 0, r.url, r.host.Catalog())
	t.Cleanup(p.closeIdle)

	l, err := p.open(nil)
	require.NoError(t, err)

	require.Eventually(t, func() bool { return l.tick() >= 15 }, 30*time.Second, time.Millisecond)

	// Record when the client sees the stream close with GOODBYE_REASON_STOPPING.
	sessionClosed := make(chan struct{})
	go func() {
		defer close(sessionClosed)

		_ = l.ended()

		record("session.closed")
	}()

	// Ignore any events recorded while building the scratch schema for wire binding.
	mu.Lock()
	events = nil
	mu.Unlock()

	wrapped.armShutdownRecord()
	require.NoError(t, r.stop())
	<-sessionClosed

	mu.Lock()

	got := append([]string(nil), events...)
	mu.Unlock()

	t.Logf("shutdown events: %v", got)

	require.Equal(t, link.committed(), finalSnapTick, "final snapshot must capture the last committed tick")
	require.Equal(t, finalSnapTick, durableAt, "link.Durable must report the final snapshot tick")

	// Assert exact causal ordering of the shutdown steps.
	idx := func(name string) int {
		for i, e := range got {
			if e == name {
				return i
			}
		}

		return -1
	}

	iSnap := idx("snapshot.write")
	iDurable := idx("link.durable")
	iFlush := idx("link.flush")
	iLinkClose := idx("link.close")
	iGameClose := idx("game.close")

	require.NotEqual(t, -1, iSnap, "events: %v", got)
	require.NotEqual(t, -1, iDurable, "events: %v", got)
	require.NotEqual(t, -1, iFlush, "events: %v", got)
	require.NotEqual(t, -1, iLinkClose, "events: %v", got)
	require.NotEqual(t, -1, iGameClose, "events: %v", got)

	assert.Less(t, iSnap, iDurable, "final snapshot must be written before link.Durable: %v", got)
	assert.Less(t, iDurable, iFlush, "link.Durable must precede link.Flush: %v", got)
	assert.Less(t, iFlush, iLinkClose, "link.Flush must precede link.Close: %v", got)
	assert.Less(t, iLinkClose, iGameClose, "link.Close must precede game.Close: %v", got)

	// Next boot restores cleanly at finalSnapTick.
	next := boot(t, options(t, dir, factory), factory)
	rec := next.host.Recovery()
	require.NoError(t, next.host.Close())

	assert.False(t, rec.Fresh)
	assert.Equal(t, finalSnapTick, rec.Tick)
	assert.Equal(t, finalSnapTick, rec.Snapshot)
}

type orderLink struct {
	*recordingLink

	record    func(string)
	onDurable func(world.TickNum)

	mu    sync.Mutex
	armed bool
}

func (l *orderLink) armShutdownRecord() {
	l.mu.Lock()
	l.armed = true
	l.mu.Unlock()
}

func (l *orderLink) Durable(through world.TickNum) {
	l.recordingLink.Durable(through)

	l.mu.Lock()
	armed := l.armed
	l.mu.Unlock()

	if armed {
		l.onDurable(through)
		l.record("link.durable")
	}
}

// TestSlowDrainLeavesTheSnapshotItsBudget: a client that stops reading holds its session's last
// frames for as long as the shutdown lets it, which is the whole of the sessions' budget. The
// final snapshot has a budget of its own all the same: the shard stops cleanly, and the last
// snapshot is written, so that the next start restores at the last tick.
func TestSlowDrainLeavesTheSnapshotItsBudget(t *testing.T) {
	t.Parallel()

	const timeout = 9 * time.Second

	dir := t.TempDir()
	factory := game(1)

	opts := options(t, dir, factory)
	opts.ShutdownTimeout = timeout
	// No periodic snapshots, so only the shutdown snapshot can exist.
	opts.SnapshotRate = 0
	// Neither the lag policy nor the queue's bound ends the session: only the shutdown does.
	opts.Sessions.LagLimit = time.Hour
	opts.Sessions.QueueBytes = 1 << 30

	r := serve(t, opts, factory)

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

	require.Zero(t, r.host.SessionStats().Lagged)
	require.True(t, l.open())

	silent := make([]*silentSession, 3)
	for i := range silent {
		silent[i] = openSilent(t, r, fmt.Sprintf("silent-%d", i))
	}

	start := time.Now()
	stopped := r.stop()
	took := time.Since(start)

	close(release)

	t.Logf("the shutdown took %v", took)

	assert.GreaterOrEqual(t, took, server.SessionsDrain(opts))
	assert.LessOrEqual(t, took, timeout)

	for _, c := range silent {
		assert.Equal(t, byeStopping, c.awaitGoodbye(t).GetReason(), "%s", c.name)
	}

	byes := r.host.Goodbyes()
	t.Logf("goodbyes: %s", byes)
	assert.Equal(t, uint64(len(silent)), byes.Unanswered, "goodbyes: %s", byes)
	assert.Equal(t, uint64(1), byes.Unwritten+byes.Cut, "goodbyes: %s", byes)

	// The next start finds the shutdown's snapshot at the last tick.
	next := boot(t, options(t, dir, factory), factory)
	rec := next.host.Recovery()
	require.NoError(t, next.host.Close())

	t.Logf("recovery: snapshot %d, tick %d", rec.Snapshot, rec.Tick)
	assert.Positive(t, rec.Tick)
	assert.Equal(t, rec.Tick, rec.Snapshot, "the last snapshot was not written")

	require.NoError(t, stopped, "the shard did not stop cleanly")
}

// TestAShutdownWaitsBrieflyForClientsThatDoNotAnswer: a client that reads the shard's goodbye and
// does not close its half of the stream is waited for no longer than the teardown grace when the
// shard is stopping.
func TestAShutdownWaitsBrieflyForClientsThatDoNotAnswer(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	factory := game(1)

	opts := options(t, dir, factory)
	opts.ShutdownTimeout = server.DefaultShutdownTimeout
	opts.SnapshotRate = 0

	r := serve(t, opts, factory)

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

	next := boot(t, options(t, dir, factory), factory)
	rec := next.host.Recovery()
	require.NoError(t, next.host.Close())

	assert.Positive(t, rec.Tick)
	assert.Equal(t, rec.Tick, rec.Snapshot, "the last snapshot was not written")

	require.NoError(t, stopped, "the shard did not stop cleanly")
}

// byeStopping is the reason of the goodbye a stopping shard says.
const byeStopping = worldv3.GoodbyeReason_GOODBYE_REASON_STOPPING

// silentSession is a client that opens a session, reads everything the shard sends, and never
// closes its half of the stream, not even after the shard's goodbye.
type silentSession struct {
	name    string
	goodbye chan *worldv3.Goodbye
}

// openSilent opens a silent session as the named identity and waits for its baseline.
func openSilent(t *testing.T, r *running, name string) *silentSession {
	t.Helper()

	httpClient, closeIdle := session.NewH2CClient()
	t.Cleanup(closeIdle)

	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)

	stream := worldv3connect.NewSessionServiceClient(httpClient, r.url).Open(ctx)
	stream.RequestHeader().Set(session.DevPlayerIDHeader, name)

	hello := worldsync.NewMirror(r.host.Catalog()).Hello()
	require.NoError(t, stream.Send(&worldv3.ClientMessage{Kind: &worldv3.ClientMessage_Hello{Hello: hello}}))

	c := &silentSession{name: name, goodbye: make(chan *worldv3.Goodbye, 1)}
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
func (c *silentSession) awaitGoodbye(t *testing.T) *worldv3.Goodbye {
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
// Sessions.TeardownGrace, even a session stuck in a flow-controlled write is forced closed under
// the clamped teardown grace so shutdown finishes cleanly well under TeardownGrace.
func TestShortShutdownTimeoutClampsTeardownAndFinishesCleanly(t *testing.T) {
	t.Parallel()

	factory := game(1)
	opts := options(t, t.TempDir(), factory)
	opts.Debug = true
	opts.ShutdownTimeout = 900 * time.Millisecond
	opts.Sessions.TeardownGrace = 5 * time.Second
	opts.SnapshotRate = 0
	opts.Sessions.LagLimit = time.Hour
	opts.Sessions.QueueBytes = 1 << 30

	assert.Zero(t, server.SessionsDrain(opts), "clamped teardown leaves zero pre-cutoff drain")

	r := serve(t, opts, factory)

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
// teardown grace for a short ShutdownTimeout only applies during shutdown.
func TestNormalOpKeepsConfiguredTeardownGraceUnderShortShutdownTimeout(t *testing.T) {
	t.Parallel()

	factory := game(1)
	opts := options(t, t.TempDir(), factory)
	opts.ShutdownTimeout = 900 * time.Millisecond
	opts.Sessions.TeardownGrace = 5 * time.Second
	opts.SnapshotRate = 0
	opts.Sessions.LagLimit = time.Hour
	opts.Sessions.QueueBytes = 1 << 30

	r := serve(t, opts, factory)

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

	before := r.host.SessionStats().Superseded
	p.window = 0

	second, err := p.open(nil)
	require.NoError(t, err)

	defer second.close()

	require.Eventually(t, func() bool {
		return r.host.SessionStats().Superseded > before
	}, 30*time.Second, time.Millisecond)

	time.Sleep(1500 * time.Millisecond)
	close(release)

	ended := old.ended()
	require.Error(t, ended)
	assert.Equal(t, connect.CodeAborted, connect.CodeOf(ended), "unexpected end error: %v", ended)
	assert.ErrorContains(t, ended, "superseded")
}
