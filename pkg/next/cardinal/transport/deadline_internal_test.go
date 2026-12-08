package transport

import (
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// deadlineWriter is a response whose write deadlines are recorded.
type deadlineWriter struct {
	http.ResponseWriter

	mu  sync.Mutex
	set []time.Time
}

func (w *deadlineWriter) SetWriteDeadline(time.Time) error {
	w.mu.Lock()
	defer w.mu.Unlock()

	w.set = append(w.set, time.Now())

	return nil
}

func (w *deadlineWriter) forced() []time.Time {
	w.mu.Lock()
	defer w.mu.Unlock()

	return append([]time.Time(nil), w.set...)
}

// TestTeardownForcesOnlyAWriteThatIsStuck: a cancelled session's response is forced closed when
// one write has lasted the grace period, and not before, and not at all while the session is in
// no write. A session that is only slow to end keeps the status it ends with.
func TestTeardownForcesOnlyAWriteThatIsStuck(t *testing.T) {
	t.Parallel()

	const grace = 40 * time.Millisecond

	var began atomic.Int64

	blockedSince := func() time.Time {
		if at := began.Load(); at != 0 {
			return time.Unix(0, at)
		}

		return time.Time{}
	}

	w := &deadlineWriter{}
	d := &streamWriteDeadline{controller: http.NewResponseController(w)}

	// The session is cancelled, and is in no write: grace after grace, nothing is forced.
	d.expireWrites(grace, blockedSince)
	time.Sleep(5 * grace) // An absence: there is nothing to wait for.
	require.Empty(t, w.forced(), "a session that was in no write was reset")

	// A write begins and does not end. It is forced once it has lasted the grace, not before.
	start := time.Now()
	began.Store(start.UnixNano())

	require.Eventually(t, func() bool { return len(w.forced()) == 1 }, 30*time.Second, time.Millisecond)
	assert.GreaterOrEqual(t, w.forced()[0].Sub(start), grace)

	// Once the handler has returned, its response is not touched again.
	d.handlerDone()
	time.Sleep(3 * grace) // An absence again.
	assert.Len(t, w.forced(), 1)
}

// TestTeardownForcesAHandlerThatDoesNotFinish: once a handler has said it is leaving, what is left
// is the write of the stream's end, which is Connect's and which a client that does not read can
// block. A response whose handler has not finished a grace period later is forced closed, whether
// or not the session was ever cancelled or in a write.
func TestTeardownForcesAHandlerThatDoesNotFinish(t *testing.T) {
	t.Parallel()

	const grace = 40 * time.Millisecond

	w := &deadlineWriter{}
	d := &streamWriteDeadline{controller: http.NewResponseController(w)}

	// The session was cancelled a while ago and is in no write.
	d.expireWrites(grace, func() time.Time { return time.Time{} })
	time.Sleep(2 * grace) // An absence: there is nothing to wait for.
	require.Empty(t, w.forced())

	left := time.Now()

	d.leave(grace)

	require.Eventually(t, func() bool { return len(w.forced()) == 1 }, 30*time.Second, time.Millisecond)
	assert.GreaterOrEqual(t, w.forced()[0].Sub(left), grace)

	// A handler that was never cancelled is watched from its return all the same.
	w = &deadlineWriter{}
	d = &streamWriteDeadline{controller: http.NewResponseController(w)}

	d.leave(grace)

	require.Eventually(t, func() bool { return len(w.forced()) == 1 }, 30*time.Second, time.Millisecond)

	// And one that finishes in time is not touched.
	w = &deadlineWriter{}
	d = &streamWriteDeadline{controller: http.NewResponseController(w)}

	d.leave(grace)
	d.handlerDone()

	time.Sleep(3 * grace) // An absence again.
	assert.Empty(t, w.forced())
}

// TestTeardownLeavesAHandlerThatReturned: a handler that returns before the grace is over is never
// forced.
func TestTeardownLeavesAHandlerThatReturned(t *testing.T) {
	t.Parallel()

	const grace = 20 * time.Millisecond

	w := &deadlineWriter{}
	d := &streamWriteDeadline{controller: http.NewResponseController(w)}

	// The session is in a write when it is cancelled, and the write ends within the grace.
	began := time.Now()

	d.expireWrites(grace, func() time.Time { return began })
	d.handlerDone()

	time.Sleep(5 * grace) // An absence: there is nothing to wait for.
	assert.Empty(t, w.forced())
}
