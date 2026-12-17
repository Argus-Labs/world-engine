package session

import (
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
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

	synctest.Test(t, func(t *testing.T) {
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
		defer d.handlerDone()

		// The session is cancelled, and is in no write: grace after grace, nothing is forced.
		d.expireWrites(grace, blockedSince)
		time.Sleep(5 * grace)
		synctest.Wait()
		require.Empty(t, w.forced(), "a session that was in no write was reset")

		// A write begins and does not end. It is forced once it has lasted the grace, not before.
		start := time.Now()
		began.Store(start.UnixNano())

		time.Sleep(2 * grace)
		synctest.Wait()
		require.Len(t, w.forced(), 1)
		assert.GreaterOrEqual(t, w.forced()[0].Sub(start), grace)

		// Once the handler has returned, its response is not touched again.
		d.handlerDone()
		time.Sleep(3 * grace)
		synctest.Wait()
		assert.Len(t, w.forced(), 1)
	})
}

// TestTeardownForcesAHandlerThatDoesNotFinish: once a handler has said it is leaving, what is left
// is the write of the stream's end, which is Connect's and which a client that does not read can
// block. A response whose handler has not finished a grace period later is forced closed, whether
// or not the session was ever cancelled or in a write.
func TestTeardownForcesAHandlerThatDoesNotFinish(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		const grace = 40 * time.Millisecond

		w := &deadlineWriter{}

		d := &streamWriteDeadline{controller: http.NewResponseController(w)}
		defer d.handlerDone()

		// The session was cancelled a while ago and is in no write.
		d.expireWrites(grace, func() time.Time { return time.Time{} })
		time.Sleep(2 * grace)
		synctest.Wait()
		require.Empty(t, w.forced())

		left := time.Now()

		d.leave(grace)

		time.Sleep(grace)
		synctest.Wait()
		require.Len(t, w.forced(), 1)
		assert.GreaterOrEqual(t, w.forced()[0].Sub(left), grace)

		// A handler that was never cancelled is watched from its return all the same.
		w2 := &deadlineWriter{}

		d2 := &streamWriteDeadline{controller: http.NewResponseController(w2)}
		defer d2.handlerDone()

		d2.leave(grace)

		time.Sleep(grace)
		synctest.Wait()
		require.Len(t, w2.forced(), 1)

		// And one that finishes in time is not touched.
		w3 := &deadlineWriter{}

		d3 := &streamWriteDeadline{controller: http.NewResponseController(w3)}
		defer d3.handlerDone()

		d3.leave(grace)
		d3.handlerDone()

		time.Sleep(3 * grace)
		synctest.Wait()
		assert.Empty(t, w3.forced())
	})
}

// TestTeardownLeavesAHandlerThatReturned: a handler that returns before the grace is over is never
// forced.
func TestTeardownLeavesAHandlerThatReturned(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		const grace = 20 * time.Millisecond

		w := &deadlineWriter{}

		d := &streamWriteDeadline{controller: http.NewResponseController(w)}
		defer d.handlerDone()

		// The session is in a write when it is cancelled, and the write ends within the grace.
		began := time.Now()

		d.expireWrites(grace, func() time.Time { return began })
		d.handlerDone()

		time.Sleep(5 * grace)
		synctest.Wait()
		assert.Empty(t, w.forced())
	})
}

// TestTeardownPauseStopsPollingDuringGoodbyeWait: pausing stops timer polling while waiting for
// the client's half-close, blocks a late expireWrites, and still lets leave arm the teardown timer.
func TestTeardownPauseStopsPollingDuringGoodbyeWait(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		const grace = 40 * time.Millisecond

		var polls atomic.Int32

		w := &deadlineWriter{}

		d := &streamWriteDeadline{controller: http.NewResponseController(w)}
		defer d.handlerDone()

		d.expireWrites(grace, func() time.Time {
			polls.Add(1)

			return time.Time{}
		})

		d.pause()

		time.Sleep(5 * grace)
		synctest.Wait()
		assert.Zero(t, polls.Load(), "paused deadline must not poll blockedSince")
		assert.Empty(t, w.forced())

		// A late expireWrites arriving after pause must stay paused.
		d.expireWrites(grace, func() time.Time {
			polls.Add(1)

			return time.Time{}
		})

		time.Sleep(3 * grace)
		synctest.Wait()
		assert.Zero(t, polls.Load())
		assert.Empty(t, w.forced())

		// leave resumes teardown enforcement for the final stream close.
		d.leave(grace)
		time.Sleep(grace)
		synctest.Wait()
		require.Len(t, w.forced(), 1)
	})
}

// TestTeardownPauseAfterTimerFired: an expire callback that fired just before pause() acquired the
// lock must return cleanly once pause() releases it, without panicking on a nil timer, polling
// blockedSince, or forcing a write deadline, and leave() must still arm teardown afterwards.
func TestTeardownPauseAfterTimerFired(t *testing.T) {
	t.Parallel()

	t.Run("deterministic", func(t *testing.T) {
		t.Parallel()

		synctest.Test(t, func(t *testing.T) {
			const grace = 40 * time.Millisecond

			w := &deadlineWriter{}

			d := &streamWriteDeadline{controller: http.NewResponseController(w)}
			defer d.handlerDone()

			began := time.Now().Add(-2 * grace)
			d.expireWrites(grace, func() time.Time { return began })

			// pause() stops and clears d.timer; an expire() callback that already fired and was
			// parked on d.mu runs immediately after pause() unlocks and must neither force a
			// deadline nor re-arm the timer.
			d.pause()
			d.expire()

			d.mu.Lock()
			assert.Nil(t, d.timer, "late expire after pause must not re-arm the timer")
			assert.True(t, d.paused, "deadline must remain paused after late expire")
			d.mu.Unlock()

			time.Sleep(5 * grace)
			synctest.Wait()
			assert.Empty(t, w.forced(), "late expire after pause must not force a deadline")

			// leave() still arms teardown after the paused expire returns.
			d.leave(grace)
			time.Sleep(grace)
			synctest.Wait()
			require.Len(t, w.forced(), 1)
		})
	})

	t.Run("concurrent_stress", func(t *testing.T) {
		t.Parallel()

		const (
			workers    = 8
			iterations = 100
			grace      = 200 * time.Microsecond
		)

		var wg sync.WaitGroup

		for range workers {
			wg.Go(func() {
				for range iterations {
					w := &deadlineWriter{}
					d := &streamWriteDeadline{controller: http.NewResponseController(w)}
					d.expireWrites(grace, func() time.Time { return time.Time{} })
					time.Sleep(grace)
					d.pause()
					d.leave(time.Second)
					d.handlerDone()
				}
			})
		}

		wg.Wait()
	})
}
