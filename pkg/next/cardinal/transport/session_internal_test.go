package transport

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/pkg/next/cardinal"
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
	sess := srv.newSession(t.Context(), cardinal.PlayerIdentity("a"))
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
	sess := srv.newSession(t.Context(), cardinal.PlayerIdentity("a"))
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
	sess := srv.newSession(t.Context(), cardinal.PlayerIdentity("a"))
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
	sess := srv.newSession(t.Context(), cardinal.PlayerIdentity("a"))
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
	sess := srv.newSession(t.Context(), cardinal.PlayerIdentity("a"))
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
	sess := srv.newSession(t.Context(), cardinal.PlayerIdentity("a"))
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
		sess := srv.newSession(t.Context(), cardinal.PlayerIdentity("a"))
		w := newWriter()

		done := serveSession(t, sess, w)

		sess.end(test.cause)
		requireEnded(t, awaitEnd(t, done), test.code, test.text)
	}

	// A client that left is not an error.
	srv := queueServer(1<<20, time.Minute)
	sess := srv.newSession(t.Context(), cardinal.PlayerIdentity("a"))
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
