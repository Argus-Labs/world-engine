package session

import (
	"context"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	worldv2 "github.com/argus-labs/world-engine/proto/gen/go/worldengine/world/v2"
	"github.com/argus-labs/world-engine/proto/gen/go/worldengine/world/v2/worldv2connect"
	"github.com/argus-labs/world-engine/world"
	worldsync "github.com/argus-labs/world-engine/world/sync"
	"github.com/argus-labs/world-engine/world/wire"
)

// writer is a stream that blocks every write until it is opened, or the session it writes for
// ends.
type writer struct {
	mu      sync.Mutex
	written []byte
	gate    chan struct{}
}

func newWriter() *writer {
	return &writer{gate: make(chan struct{})}
}

func (w *writer) open() { close(w.gate) }

func (w *writer) sendFor(sess *session) func(*Message) error {
	return func(msg *Message) error {
		select {
		case <-w.gate:
		case <-sess.ctx.Done():
			return context.Cause(sess.ctx)
		}

		w.mu.Lock()
		defer w.mu.Unlock()

		w.written = msg.appendTo(w.written)

		return nil
	}
}

func (w *writer) wrote() string {
	w.mu.Lock()
	defer w.mu.Unlock()

	return string(w.written)
}

func queueServer(queueBytes int, lagLimit time.Duration) *Server {
	return &Server{opts: Options{QueueBytes: queueBytes, LagLimit: lagLimit}}
}

func serveSession(t *testing.T, sess *session, w *writer) <-chan error {
	t.Helper()

	done := make(chan error, 1)

	go func() {
		defer sess.close()

		done <- sess.serve(w.sendFor(sess))
	}()

	return done
}

func awaitEnd(t *testing.T, done <-chan error) error {
	t.Helper()

	select {
	case err := <-done:
		return err
	case <-time.After(10 * time.Second):
		require.FailNow(t, "the session's writer did not return")

		return nil
	}
}

// TestSessionWritesInQueueOrder: what is queued is written in order, by one writer.
func TestSessionWritesInQueueOrder(t *testing.T) {
	t.Parallel()

	srv := queueServer(1<<20, time.Minute)
	sess := srv.newSession(t.Context(), world.PlayerIdentity("a"))
	w := newWriter()
	w.open()

	done := serveSession(t, sess, w)

	want := ""

	var wantSb98 strings.Builder

	for i := range 500 {
		piece := string(rune('a' + i%26))
		wantSb98.WriteString(piece)

		require.True(t, sess.enqueue(Message{Data: []byte(piece)}, time.Now(), queueFrame))
	}

	want += wantSb98.String()

	require.Eventually(t, func() bool { return w.wrote() == want }, 10*time.Second, time.Millisecond)
	assert.Zero(t, sess.buffered())

	sess.end(errClientGone)
	require.NoError(t, awaitEnd(t, done))
}

// TestSessionQueueOverflowEndsItAsLagged: a session whose reader stopped takes frames until its
// budget is full, and then ends as lagged, at once. Ported from the first Cardinal's
// TestSubscribeOverflowEndsReadingStreamAsLagged.
func TestSessionQueueOverflowEndsItAsLagged(t *testing.T) {
	t.Parallel()

	const frame = 1000

	srv := queueServer(4*(frame+outboundOverhead), time.Minute)
	sess := srv.newSession(t.Context(), world.PlayerIdentity("a"))
	w := newWriter() // Stopped: the first write blocks.

	done := serveSession(t, sess, w)

	now := time.Now()
	accepted := 0

	for sess.enqueue(Message{Data: make([]byte, frame)}, now, queueFrame) {
		accepted++

		require.Less(t, accepted, 100, "the queue has no bound")
	}

	// The budget is checked against what waits already, so exactly as many frames as fill it are
	// taken, and the next ends the session.
	assert.Equal(t, 4, accepted)
	requireEnded(t, awaitEnd(t, done), connect.CodeUnavailable, "lagged")
	assert.Equal(t, uint64(1), srv.Stats().Lagged)

	// Ending it again, for any reason, neither changes how it ended nor counts twice.
	sess.end(errSuperseded)
	assert.Equal(t, uint64(1), srv.Stats().Lagged)
	assert.Zero(t, srv.Stats().Superseded)
}

// TestSessionOpeningMessagesAreNotCharged: a baseline larger than the whole budget does not end
// the session that asked for it, and does not count against the frames that follow.
func TestSessionOpeningMessagesAreNotCharged(t *testing.T) {
	t.Parallel()

	srv := queueServer(4096, time.Minute)
	sess := srv.newSession(t.Context(), world.PlayerIdentity("a"))
	w := newWriter()

	done := serveSession(t, sess, w)

	now := time.Now()

	for range 8 {
		require.True(t, sess.enqueue(Message{Data: make([]byte, 64<<10)}, now, queueOpening))
	}

	assert.Zero(t, sess.buffered())
	require.True(t, sess.enqueue(Message{Data: []byte("frame")}, now, queueFrame))
	require.NoError(t, sess.ctx.Err())

	w.open()
	require.Eventually(
		t,
		func() bool { return len(w.wrote()) == 8*(64<<10)+len("frame") },
		10*time.Second,
		time.Millisecond,
	)

	sess.end(errClientGone)
	require.NoError(t, awaitEnd(t, done))
}

// TestSessionOldFrameEndsItAsLagged: a frame that is still unwritten after the lag limit ends the
// session, however little is queued.
func TestSessionOldFrameEndsItAsLagged(t *testing.T) {
	t.Parallel()

	srv := queueServer(1<<20, 50*time.Millisecond)
	sess := srv.newSession(t.Context(), world.PlayerIdentity("a"))
	w := newWriter()

	done := serveSession(t, sess, w)

	queued := time.Now()
	require.True(t, sess.enqueue(Message{Data: []byte("x")}, queued, queueFrame))

	requireEnded(t, awaitEnd(t, done), connect.CodeUnavailable, "lagged")
	assert.GreaterOrEqual(t, time.Since(queued), 50*time.Millisecond)
	assert.Equal(t, uint64(1), srv.Stats().Lagged)
}

// TestSessionAgeCountsFromTheQueue: the lag limit is counted from when a frame was queued, not
// from when its write began, so frames stuck behind a slow one are not each given the limit anew.
func TestSessionAgeCountsFromTheQueue(t *testing.T) {
	t.Parallel()

	srv := queueServer(1<<20, time.Hour)
	sess := srv.newSession(t.Context(), world.PlayerIdentity("a"))
	w := newWriter()

	done := serveSession(t, sess, w)

	// Queued an hour and a bit ago: it is over the limit by the time its write begins.
	require.True(t, sess.enqueue(Message{Data: []byte("x")}, time.Now().Add(-2*time.Hour), queueFrame))
	requireEnded(t, awaitEnd(t, done), connect.CodeUnavailable, "lagged")
}

// TestSessionFinalMessageEndsTheStreamAfterTheQueue: at shutdown, what was queued is written, and
// then the stream ends as unavailable.
func TestSessionFinalMessageEndsTheStreamAfterTheQueue(t *testing.T) {
	t.Parallel()

	srv := queueServer(64, time.Minute)
	sess := srv.newSession(t.Context(), world.PlayerIdentity("a"))
	w := newWriter()

	now := time.Now()
	require.True(t, sess.enqueue(Message{Data: []byte("one")}, now, queueFrame))
	// The queue is over its budget, and the end of the stream is still taken.
	require.True(t, sess.enqueue(Message{}, now, queueFinal))

	w.open()

	done := serveSession(t, sess, w)

	requireEnded(t, awaitEnd(t, done), connect.CodeUnavailable, "shutting down")
	assert.Equal(t, "one", w.wrote())
	assert.Zero(t, srv.Stats().Lagged)
}

// TestSessionEndStatuses: each cause a session ends with is the status its client sees.
func TestSessionEndStatuses(t *testing.T) {
	t.Parallel()

	tests := []struct {
		cause error
		code  connect.Code
		text  string
	}{
		{errSuperseded, connect.CodeAborted, "superseded"},
		{errLagged, connect.CodeUnavailable, "lagged"},
		{errFlooded, connect.CodeResourceExhausted, "flooded"},
		{errClosing, connect.CodeUnavailable, "shutting down"},
	}

	for _, test := range tests {
		srv := queueServer(1<<20, time.Minute)
		sess := srv.newSession(t.Context(), world.PlayerIdentity("a"))
		w := newWriter()

		done := serveSession(t, sess, w)

		sess.end(test.cause)
		requireEnded(t, awaitEnd(t, done), test.code, test.text)
	}

	// A client that left is not an error.
	srv := queueServer(1<<20, time.Minute)
	sess := srv.newSession(t.Context(), world.PlayerIdentity("a"))
	done := serveSession(t, sess, newWriter())

	sess.end(errClientGone)
	require.NoError(t, awaitEnd(t, done))
}

func requireEnded(t *testing.T, err error, code connect.Code, text string) {
	t.Helper()

	require.Error(t, err)
	require.Equal(t, code, connect.CodeOf(err), "%v", err)
	require.ErrorContains(t, err, text)
}

// TestSenderBudget: an identity's budget starts full, is spent one command at a time, and regains
// the rate per poll up to the burst.
func TestSenderBudget(t *testing.T) {
	t.Parallel()

	const (
		refill = 0.5
		burst  = 3
	)

	st := &sender{tokens: burst, refilled: 10}

	for i := range burst {
		assert.True(t, st.spend(10, refill, burst), "command %d of the burst", i)
	}

	assert.False(t, st.spend(10, refill, burst), "the burst is spent")
	assert.False(t, st.spend(11, refill, burst), "half a command is not a command")
	assert.True(t, st.spend(12, refill, burst))
	assert.False(t, st.spend(12, refill, burst))

	// A long silence refills to the burst and no further.
	for i := range burst {
		assert.True(t, st.spend(1000, refill, burst), "command %d after the silence", i)
	}

	assert.False(t, st.spend(1000, refill, burst))
}

// TestSessionWriteSkipsAlreadyExpiredFrame: a frame whose enqueue age already exceeds LagLimit
// ends the session immediately without calling send or creating a lagged timer.
func TestSessionWriteSkipsAlreadyExpiredFrame(t *testing.T) {
	t.Parallel()

	srv := queueServer(1<<20, 50*time.Millisecond)

	sess := srv.newSession(t.Context(), world.PlayerIdentity("a"))
	defer sess.close()

	// newSession must not arm a timer eagerly.
	assert.Nil(t, sess.lagged)

	var calls atomic.Int32

	err := sess.write(func(*Message) error {
		calls.Add(1)

		return nil
	}, &outbound{msg: Message{Data: []byte("stale")}, at: time.Now().Add(-time.Second)})

	requireEnded(t, err, connect.CodeUnavailable, "lagged")
	assert.Zero(t, calls.Load(), "expired frame must not be written to the stream")
	assert.Equal(t, uint64(1), srv.Stats().Lagged)
}

// TestOptionsNormalizeRejectsNegativeLimits: negative options (other than documented sentinels
// CommandRate and GoodbyeWait) and overflowing MaxPending are rejected instead of defaulted.
func TestOptionsNormalizeRejectsNegativeLimits(t *testing.T) {
	t.Parallel()

	shard, err := world.New(world.Module("opts"))
	require.NoError(t, err)

	schema, err := wire.Reflect(shard.Schema())
	require.NoError(t, err)

	catalog, err := wire.Bind(shard.Schema(), wire.NewLock(schema))
	require.NoError(t, err)

	builder, err := worldsync.NewBuilder(shard, catalog)
	require.NoError(t, err)

	base := func() Options {
		return Options{
			Catalog:       catalog,
			Builder:       builder,
			Authenticator: DevAuthenticator{},
			TickRate:      20,
		}
	}

	cases := []struct {
		name   string
		mutate func(*Options)
	}{
		{"negative QueueBytes", func(o *Options) { o.QueueBytes = -1 }},
		{"negative LagLimit", func(o *Options) { o.LagLimit = -time.Second }},
		{"negative TeardownGrace", func(o *Options) { o.TeardownGrace = -time.Second }},
		{"negative RefusalWait", func(o *Options) { o.RefusalWait = -time.Second }},
		{"negative GoodbyeWaiters", func(o *Options) { o.GoodbyeWaiters = -1 }},
		{"NaN CommandRate", func(o *Options) { o.CommandRate = math.NaN() }},
		{"Inf CommandRate", func(o *Options) { o.CommandRate = math.Inf(1) }},
		{"negative CommandBurst", func(o *Options) { o.CommandBurst = -1 }},
		{"negative MaxPending", func(o *Options) { o.MaxPending = -1 }},
		{"overflowing MaxPending", func(o *Options) { o.MaxPending = math.MaxInt32 }},
		{"negative DedupeWindow", func(o *Options) { o.DedupeWindow = -1 }},
		{"negative Retention", func(o *Options) { o.Retention = -time.Second }},
		{"negative MaxMessageBytes", func(o *Options) { o.MaxMessageBytes = -1 }},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			opts := base()
			tc.mutate(&opts)

			_, err := New(opts)
			require.Error(t, err)
		})
	}

	// Documented negative sentinels remain valid.
	opts := base()
	opts.CommandRate = -1
	opts.GoodbyeWait = -1

	srv, err := New(opts)
	require.NoError(t, err)
	require.NotNil(t, srv)
}

// TestOpenWithoutCountReceivedOrExpireReadDoesNotPanic: open handles missing countReceived and
// clean client half-close without calling expireRead or panicking.
func TestOpenWithoutCountReceivedOrExpireReadDoesNotPanic(t *testing.T) {
	t.Parallel()

	shard, err := world.New(world.Module("open"))
	require.NoError(t, err)

	schema, err := wire.Reflect(shard.Schema())
	require.NoError(t, err)

	catalog, err := wire.Bind(shard.Schema(), wire.NewLock(schema))
	require.NoError(t, err)

	builder, err := worldsync.NewBuilder(shard, catalog)
	require.NoError(t, err)

	srv, err := New(Options{
		Catalog:       catalog,
		Builder:       builder,
		Authenticator: DevAuthenticator{},
		TickRate:      20,
		GoodbyeWait:   -1,
	})
	require.NoError(t, err)

	// Mount open handler without countReceived, wrapped with a ResponseWriter that records
	// SetReadDeadline calls to verify clean half-close does not poison the connection.
	var readDeadlines atomic.Int32

	mux := http.NewServeMux()
	mux.Handle(worldv2connect.SessionServiceOpenProcedure, connect.NewBidiStreamHandler(
		worldv2connect.SessionServiceOpenProcedure, srv.open, handlerCodecs(),
	))

	wrapped := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rw := &readDeadlineSpy{ResponseWriter: w, calls: &readDeadlines}
		srv.identified(withStreamWriteDeadline(mux)).ServeHTTP(rw, r)
	})

	ts := httptest.NewUnstartedServer(wrapped)
	ts.EnableHTTP2 = true
	ts.Config.Protocols = h2cProtocols()
	ts.Start()
	t.Cleanup(ts.Close)

	httpClient, closeIdle := NewH2CClient()
	t.Cleanup(closeIdle)

	hash := catalog.SchemaHash()
	hello := &worldv2.ClientHello{ProtocolEpoch: catalog.Epoch(), SchemaHash: hash[:]}

	cs, err := NewClient(httpClient, ts.URL).Open(t.Context(), hello, DevPlayer("alice"))
	require.NoError(t, err)

	// Read hello so the session is live, then close the client's sending half cleanly before
	// ending the session from the server side.
	_, err = cs.Receive()
	require.NoError(t, err)

	require.NoError(t, cs.closeRequest())

	// Wait for the server's reader to observe EOF, then shut down the server cleanly.
	require.Eventually(t, func() bool {
		srv.mu.Lock()
		sess := srv.sessions[world.PlayerIdentity("alice")]
		srv.mu.Unlock()

		return sess != nil && sess.clientHalf.Load() == halfClosed
	}, 5*time.Second, time.Millisecond)

	require.NoError(t, srv.Shutdown(t.Context()))
	require.NoError(t, cs.Close())
	assert.Zero(t, readDeadlines.Load(), "clean client half-close must not call SetReadDeadline")
}

type readDeadlineSpy struct {
	http.ResponseWriter

	calls *atomic.Int32
}

func (r *readDeadlineSpy) SetReadDeadline(t time.Time) error {
	r.calls.Add(1)

	return http.NewResponseController(r.ResponseWriter).SetReadDeadline(t)
}

func (r *readDeadlineSpy) Flush() {
	_ = http.NewResponseController(r.ResponseWriter).Flush()
}

func (r *readDeadlineSpy) Unwrap() http.ResponseWriter {
	return r.ResponseWriter
}

// TestClientSessionConcurrentSendGoodbyeAndClose: Send, Receive (goodbye), and Close can race
// cleanly under -race and Close always finishes without leaking the stream.
func TestClientSessionConcurrentSendGoodbyeAndClose(t *testing.T) {
	t.Parallel()

	shard, err := world.New(world.Module("clientrace"))
	require.NoError(t, err)

	schema, err := wire.Reflect(shard.Schema())
	require.NoError(t, err)

	catalog, err := wire.Bind(shard.Schema(), wire.NewLock(schema))
	require.NoError(t, err)

	builder, err := worldsync.NewBuilder(shard, catalog)
	require.NoError(t, err)

	srv, err := New(Options{
		Catalog:       catalog,
		Builder:       builder,
		Authenticator: DevAuthenticator{},
		TickRate:      20,
		GoodbyeWait:   200 * time.Millisecond,
	})
	require.NoError(t, err)

	mux := http.NewServeMux()
	mux.Handle(srv.Handler())

	ts := httptest.NewUnstartedServer(mux)
	ts.EnableHTTP2 = true
	ts.Config.Protocols = h2cProtocols()
	ts.Start()
	t.Cleanup(ts.Close)

	httpClient, closeIdle := NewH2CClient()
	t.Cleanup(closeIdle)

	hash := catalog.SchemaHash()
	hello := &worldv2.ClientHello{ProtocolEpoch: catalog.Epoch(), SchemaHash: hash[:]}

	cs1, err := NewClient(httpClient, ts.URL).Open(t.Context(), hello, DevPlayer("alice"))
	require.NoError(t, err)

	_, err = cs1.Receive()
	require.NoError(t, err)

	// Hammer Send on cs1 while cs2 supersedes cs1 (triggering a goodbye) and Close races with both.
	var wg sync.WaitGroup

	wg.Go(func() {
		for seq := uint64(1); seq <= 50; seq++ {
			if err := cs1.Send(seq, 1, nil); err != nil {
				return
			}
		}
	})

	wg.Go(func() {
		for {
			if _, err := cs1.Receive(); err != nil {
				return
			}
		}
	})

	cs2, err := NewClient(httpClient, ts.URL).Open(t.Context(), hello, DevPlayer("alice"))
	require.NoError(t, err)

	_, err = cs2.Receive()
	require.NoError(t, err)

	_ = cs1.Close()

	wg.Wait()

	require.NoError(t, cs2.Close())
	require.NoError(t, srv.Shutdown(t.Context()))
}

// TestRegisterCancelsSupersededSessionBeforePublishingOpen: register must cancel the replaced
// session under s.mu before inserting the replacement into s.sessions or s.inbox so the tick loop
// cannot Poll and attach the replacement while the superseded session's context is still live.
func TestRegisterCancelsSupersededSessionBeforePublishingOpen(t *testing.T) {
	t.Parallel()

	shard, err := world.New(world.Module("supersede-register"))
	require.NoError(t, err)

	schema, err := wire.Reflect(shard.Schema())
	require.NoError(t, err)

	catalog, err := wire.Bind(shard.Schema(), wire.NewLock(schema))
	require.NoError(t, err)

	builder, err := worldsync.NewBuilder(shard, catalog)
	require.NoError(t, err)

	srv, err := New(Options{
		Catalog:       catalog,
		Builder:       builder,
		Authenticator: DevAuthenticator{},
		TickRate:      20,
	})
	require.NoError(t, err)

	id := world.PlayerIdentity("alice")
	hash := catalog.SchemaHash()
	hello := &worldv2.ClientHello{ProtocolEpoch: catalog.Epoch(), SchemaHash: hash[:]}

	s1 := srv.newSession(t.Context(), id)
	defer s1.close()

	require.NoError(t, srv.register(s1, hello))
	srv.Poll()

	s2 := srv.newSession(t.Context(), id)
	defer s2.close()

	// Wrap s1.cancel to observe srv.sessions and srv.inbox at the exact moment register cancels s1.
	// Both must still reflect s1 (and not yet contain s2's arrivalOpen) when s1 is cancelled.
	var (
		cancelCalled    bool
		sessionAtCancel *session
		s2InInbox       bool
	)

	origCancel := s1.cancel
	s1.cancel = func(cause error) {
		cancelCalled = true
		sessionAtCancel = srv.sessions[id]

		for _, a := range srv.inbox {
			if a.kind == arrivalOpen && a.sess == s2 {
				s2InInbox = true
			}
		}

		origCancel(cause)
	}

	require.NoError(t, srv.register(s2, hello))

	assert.True(t, cancelCalled, "register must cancel the superseded session")
	assert.Same(t, s1, sessionAtCancel, "s1 must be cancelled before s.sessions[id] switches to s2")
	assert.False(t, s2InInbox, "s1 must be cancelled before arrivalOpen(s2) is appended to s.inbox")
	require.Error(t, s1.ctx.Err())
	require.ErrorIs(t, context.Cause(s1.ctx), errSuperseded)

	srv.mu.Lock()
	gotSession := srv.sessions[id]
	foundOpen := false

	for _, a := range srv.inbox {
		if a.kind == arrivalOpen && a.sess == s2 {
			foundOpen = true
		}
	}

	srv.mu.Unlock()

	assert.Same(t, s2, gotSession)
	assert.True(t, foundOpen)
}

// TestPublishSkipsSupersededSessionBeforeDetach: defense-in-depth — even if a superseded session
// has not yet been detached from the builder and its context is still uncancelled, Publish must
// deliver frames only to the identity's live session (t.live[id]).
func TestPublishSkipsSupersededSessionBeforeDetach(t *testing.T) {
	t.Parallel()

	shard, err := world.New(world.Module("supersede-publish"))
	require.NoError(t, err)

	schema, err := wire.Reflect(shard.Schema())
	require.NoError(t, err)

	catalog, err := wire.Bind(shard.Schema(), wire.NewLock(schema))
	require.NoError(t, err)

	builder, err := worldsync.NewBuilder(shard, catalog)
	require.NoError(t, err)

	srv, err := New(Options{
		Catalog:       catalog,
		Builder:       builder,
		Authenticator: DevAuthenticator{},
		TickRate:      20,
	})
	require.NoError(t, err)

	id := world.PlayerIdentity("alice")

	s1 := srv.newSession(t.Context(), id)
	defer s1.close()

	s2 := srv.newSession(t.Context(), id)
	defer s2.close()

	now := time.Now()
	srv.tick.attach(s1, now)
	srv.tick.attach(s2, now)

	require.True(t, s1.attached)
	require.True(t, s2.attached)
	require.Same(t, s1, srv.tick.bySyncID[s1.syncID])
	require.Same(t, s2, srv.tick.bySyncID[s2.syncID])
	require.Same(t, s2, srv.tick.live[id])
	require.NoError(t, s1.ctx.Err())

	s1Before := len(s1.queue)
	s2Before := len(s2.queue)

	res, err := shard.Tick()
	require.NoError(t, err)

	res.Replies = []world.Reply{{Sender: id, Seq: 1, Code: world.CodeOK}}

	srv.Committed(res.Tick, nil)

	frames, err := builder.Build(res)
	require.NoError(t, err)
	require.Len(t, frames, 2, "builder must emit a frame for both attached sessions of the identity")

	srv.Publish(res.Tick, frames)

	assert.Len(t, s1.queue, s1Before, "superseded session must not receive published frames")
	assert.Len(t, s2.queue, s2Before+1, "live session must receive the published frame")

	srv.tick.detach(s1)
	assert.Same(t, s2, srv.tick.live[id])
	srv.tick.detach(s2)
	assert.Nil(t, srv.tick.live[id])
}
