package session

import (
	"context"
	"net/http"
	"sync"
	"time"

	"github.com/argus-labs/world-engine/proto/gen/go/worldengine/world/v3/worldv3connect"
)

// -------------------------------------------------------------------------------------------------
// Forced stream teardown
// -------------------------------------------------------------------------------------------------

// Cancelling a stream handler's context does not unblock a write in progress. Over HTTP/2, a
// response write to a client that stopped reading waits for flow-control window that never
// arrives, so a superseded or lagged session could stay blocked forever. Connect hides the
// http.ResponseWriter, so this middleware captures an http.ResponseController for each session
// stream request. Once a cancelled session has been in one write for the grace period, a write
// deadline in the past is set: the HTTP/2 server then resets the stream (RST_STREAM) and every
// blocked or later write on it fails. Over HTTP/1.1 the deadline applies to the connection, so
// every write on it fails. A reset costs the client the status the stream would have ended with,
// so a session that is merely slow to end, on a busy machine, is not reset: only a write that
// has not moved for the whole grace period is. The last write of a stream is not the session's
// but Connect's, of the stream's end, after the handler has returned: in the Connect and gRPC-Web
// protocols it is flow-controlled like any message. So a handler says when it is leaving, and a
// response whose handler has not finished a grace period after that is forced closed too. The
// refusal of a client of another protocol epoch is written with no session, and counts as leaving.
//
// A request whose caller the authenticator does not name never reaches a handler, and has no
// session whose writes could be watched: it is refused under two plain deadlines of its own, one
// for what is read of it and one for the write of the refusal (see turnAway).
//
// Two things are not covered. A client whose whole TCP connection is stalled: the reset frame
// itself cannot be written, so only the connection's own failure releases the writes. And what
// Connect writes for a request it refuses before the handler runs, such as one in an encoding the
// service does not speak: a caller who is refused there and does not read holds a goroutine of
// the server until its connection closes, as one who does not read a unary response does.

type streamWriteDeadlineKey struct{}

// withStreamWriteDeadline makes a streamWriteDeadline available to the handlers of the two RPCs
// that carry a session stream.
func withStreamWriteDeadline(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case worldv3connect.SessionServiceOpenProcedure, worldv3connect.SessionServiceSubscribeProcedure:
		default:
			next.ServeHTTP(w, r)
			return
		}

		deadline := &streamWriteDeadline{controller: http.NewResponseController(w)}
		defer deadline.handlerDone()

		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), streamWriteDeadlineKey{}, deadline)))
	})
}

func streamWriteDeadlineFromContext(ctx context.Context) *streamWriteDeadline {
	deadline, _ := ctx.Value(streamWriteDeadlineKey{}).(*streamWriteDeadline)
	return deadline
}

// streamWriteDeadline forces one response's writes to fail. A ResponseController must not be used
// after its handler returns, so the timer only touches it while the handler is still running.
type streamWriteDeadline struct {
	mu         sync.Mutex
	controller *http.ResponseController
	timer      *time.Timer
	done       bool
	paused     bool
	// grace is how long a write may be in progress before it is forced to fail, and blockedSince
	// reports when the write in progress began, or the zero time when there is none.
	grace        time.Duration
	blockedSince func() time.Time
	// left is when the handler said it was leaving, or the zero time before that.
	left time.Time
}

// expireWrites watches the response from now until its handler returns, and forces its writes to
// fail once one has been in progress for grace.
func (d *streamWriteDeadline) expireWrites(grace time.Duration, blockedSince func() time.Time) {
	d.mu.Lock()
	defer d.mu.Unlock()

	if d.done || d.paused || d.timer != nil {
		return
	}

	d.grace, d.blockedSince = grace, blockedSince
	d.timer = time.AfterFunc(grace, d.expire)
}

// pause stops watching writes while the handler waits for the client to close its half after a
// goodbye. leave arms the timer again before the handler returns to Connect.
func (d *streamWriteDeadline) pause() {
	d.mu.Lock()
	defer d.mu.Unlock()

	if d.done || !d.left.IsZero() {
		return
	}

	d.paused = true
	d.blockedSince = nil

	if d.timer != nil {
		d.timer.Stop()
		d.timer = nil
	}
}

// leave is called by a handler that is about to return. What is left is the write of the stream's
// end, which a client that does not read can block: the response is forced closed if the handler
// has not finished within grace of now.
func (d *streamWriteDeadline) leave(grace time.Duration) {
	d.mu.Lock()
	defer d.mu.Unlock()

	if d.done {
		return
	}

	d.paused = false
	d.grace, d.left = grace, time.Now()

	if d.timer == nil {
		d.timer = time.AfterFunc(grace, d.expire)
	} else {
		d.timer.Reset(grace)
	}
}

// shorten lowers the grace period of an active deadline during shutdown so a session that was
// already tearing down under a longer normal-operation TeardownGrace does not outlive the
// shutdown budget.
func (d *streamWriteDeadline) shorten(grace time.Duration) {
	d.mu.Lock()
	defer d.mu.Unlock()

	if d.done || d.paused || d.timer == nil || grace >= d.grace {
		return
	}

	d.grace = grace

	since := d.left
	if since.IsZero() && d.blockedSince != nil {
		since = d.blockedSince()
	}

	if since.IsZero() {
		d.timer.Reset(grace)
		return
	}

	if wait := grace - time.Since(since); wait > 0 {
		d.timer.Reset(wait)
		return
	}

	d.timer.Stop()
	// A deadline in the past fails the pending write immediately (HTTP/2 resets the stream).
	_ = d.controller.SetWriteDeadline(time.Unix(1, 0))
}

// expire forces the writes to fail if one has been in progress for the grace period, or the
// handler has been leaving for that long, and looks again later if not.
func (d *streamWriteDeadline) expire() {
	d.mu.Lock()
	defer d.mu.Unlock()

	if d.done || d.paused || d.timer == nil {
		return
	}

	since := d.left
	if since.IsZero() && d.blockedSince != nil {
		since = d.blockedSince()
	}

	if since.IsZero() {
		d.timer.Reset(d.grace)

		return
	}

	if wait := d.grace - time.Since(since); wait > 0 {
		d.timer.Reset(wait)

		return
	}

	// A deadline in the past fails the pending write immediately (HTTP/2 resets the stream).
	_ = d.controller.SetWriteDeadline(time.Unix(1, 0))
}

// expireRead makes the request's pending and later reads fail, which releases a goroutine that
// waits for the client's next message. It reports whether the server took the deadline.
func (d *streamWriteDeadline) expireRead() bool {
	d.mu.Lock()
	defer d.mu.Unlock()

	if d.done {
		return false
	}

	return d.controller.SetReadDeadline(time.Unix(1, 0)) == nil
}

func (d *streamWriteDeadline) handlerDone() {
	d.mu.Lock()
	defer d.mu.Unlock()

	d.done = true
	if d.timer != nil {
		d.timer.Stop()
	}
}
