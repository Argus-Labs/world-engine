package transport

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"connectrpc.com/connect"

	"github.com/argus-labs/world-engine/pkg/cardinal"
	"github.com/argus-labs/world-engine/pkg/cardinal/replica"
)

// The causes a session's context is cancelled with. Each decides the status its stream ends with.
var (
	// errSuperseded ends a session replaced by a newer session of the same identity. Clients see
	// it as CodeAborted.
	errSuperseded = errors.New("session superseded by a newer session for this identity")
	// errLagged ends a session whose client fell too far behind: its queue was full, or a frame
	// waited Options.LagLimit to be written. Clients see it as CodeUnavailable and reconnect.
	errLagged = errors.New("session lagged: the client is not reading frames fast enough")
	// errFlooded ends a session that sent more commands than a tick takes while earlier ones were
	// still waiting. Clients see it as CodeResourceExhausted.
	errFlooded = errors.New("session flooded: too many commands are waiting for a tick")
	// errOversized ends a session whose client sent a message larger than
	// Options.MaxMessageBytes. Clients are told FLOODED, and see it as CodeResourceExhausted.
	errOversized = errors.New("session ended: the client sent a message larger than the shard takes")
	// errStalled ends a session whose replies to durable commands were held for ticks the journal
	// had not made durable until Options.HeldBytes of them waited. Clients see it as
	// CodeUnavailable and reconnect.
	errStalled = errors.New(
		"session stalled: the shard's journal is behind, and the replies to its durable commands could not be kept",
	)
	// errClosing ends every session when the server shuts down. Clients see it as CodeUnavailable.
	errClosing = errors.New("the shard is shutting down")
	// errClientGone ends a session whose client closed or broke its stream. Nobody sees it.
	errClientGone = errors.New("the client ended the stream")
	// errOtherSpace refuses a Send whose caller names another sequence space than the one its
	// identity's session counts in. Clients see it as CodeFailedPrecondition.
	errOtherSpace = errors.New("the caller's session belongs to another instance of its identity")
)

// session is one open session stream: the queue of what the shard has for the client, and the
// writer that drains it.
//
// Three parties touch a session. The stream's handler goroutine is its only writer. The tick loop
// enqueues, without ever blocking. And any goroutine may cancel it, with the cause that decides
// how its stream ends.
type session struct {
	serial   uint64
	identity cardinal.Identity
	srv      *Server
	// space names the sequence space the session's command numbers are counted in: the reconnect
	// token of its ServerHello says it. It is set when the session is registered and never changes.
	space uint32
	// retired is set once the session has left the registry and the tick loop has been told.
	retired bool // Guarded by srv.mu.
	// clientHalf is how the client's half of the stream ended, once it has: halfClosed and the
	// values after it. The goroutine that reads the stream sets it before it returns.
	clientHalf atomic.Uint32

	ctx    context.Context //nolint:containedctx // the session's own lifetime, not a request's
	cancel context.CancelCauseFunc
	// counted is set once the session's end has been counted in the server's statistics.
	counted atomic.Bool
	// lagged is armed during each write and ends the session as lagged when it fires.
	lagged *time.Timer

	// What waits for the writer, oldest first.
	mu          sync.Mutex
	queue       []outbound // Guarded by mu.
	spare       []outbound // Guarded by mu. The slice the writer drained last, to be filled next.
	queuedBytes int        // Guarded by mu. Counts a message until it is written.
	// ready is signalled after each enqueue; capacity 1.
	ready chan struct{}

	// pending counts the session's commands that no tick has taken yet.
	pending atomic.Int32
	// writing is when the write in progress began, in Unix nanoseconds, or zero between writes.
	writing atomic.Int64

	// The rest belongs to the tick loop's goroutine.

	// replica is the session's ID in the builder, valid while attached is set.
	replica  replica.SessionID
	attached bool
	// baselineTick is the tick the session's baseline was taken at: its frames start after it.
	baselineTick cardinal.TickNum
}

// newSession returns a session of id that lives until ctx ends or the session is ended. Its
// handler calls close when it is done.
func (s *Server) newSession(ctx context.Context, id cardinal.Identity) *session {
	ctx, cancel := context.WithCancelCause(ctx)

	sess := &session{
		serial:   s.serial.Add(1),
		identity: id,
		srv:      s,
		ctx:      ctx,
		cancel:   cancel,
		ready:    make(chan struct{}, 1),
	}

	sess.lagged = time.AfterFunc(s.opts.LagLimit, func() { sess.end(errLagged) })
	sess.lagged.Stop()

	return sess
}

// close releases what the session holds once its handler is done.
func (s *session) close() {
	s.lagged.Stop()
	s.cancel(nil)
}

// end ends the session with cause, which decides the status its stream ends with. The first cause
// a session is given stands, and is the one counted. It is counted before the session's context
// ends, so that whatever sees the session end finds it in Stats: the call that ended it, the
// session's writer, the handler. Counted after, the end could be seen before the count, and a
// call that ended the session while another goroutine was ending it too could return with the
// count still to come. A call that comes while another is ending the session waits for that one,
// and returns with the session ended by the other's cause.
func (s *session) end(cause error) {
	if !s.counted.CompareAndSwap(false, true) {
		<-s.ctx.Done()

		return
	}

	// A session whose request ended first has the request's cause, and is not counted.
	if s.ctx.Err() == nil {
		switch stats := &s.srv.stats; {
		case errors.Is(cause, errSuperseded):
			stats.superseded.Add(1)
		case errors.Is(cause, errLagged):
			stats.lagged.Add(1)
		case errors.Is(cause, errFlooded):
			stats.flooded.Add(1)
		case errors.Is(cause, errStalled):
			stats.stalled.Add(1)
		}
	}

	s.cancel(cause)
}

// outbound is one message waiting to be written.
type outbound struct {
	msg Message
	// at is when the message was queued. The session is lagged when it is still unwritten
	// Options.LagLimit later.
	at time.Time
	// size is what the message is charged against Options.QueueBytes: nothing for an opening
	// message.
	size int
	// final marks the end of the stream at a server shutdown: everything before it is written,
	// and then the stream ends.
	final bool
}

// queueMode says how a message is counted against the session's queue budget.
type queueMode uint8

const (
	// queueFrame is a tick's frame: charged, and refused by a full queue.
	queueFrame queueMode = iota
	// queueOpening is the hello or a baseline part. It is neither charged nor refused: a baseline
	// is as large as the world, and a session that asked for one has nothing to be behind on yet.
	// The age limit still applies to it.
	queueOpening
	// queueFinal is the end of the stream at a server shutdown.
	queueFinal
)

// outboundOverhead is charged per queued message on top of its encoded size, for the queue entry,
// so a burst of empty frames is bounded too.
const outboundOverhead = 128

// enqueue hands a message to the session's writer without blocking. A session whose unwritten
// frames already fill its budget ends as lagged instead, so a stopped reader cannot grow without
// bound. The budget is checked against what is already waiting, so one frame larger than the
// whole budget is still accepted by a session that has kept up. A reader that is merely behind is
// ended by age, not by this limit: see write.
func (s *session) enqueue(msg Message, now time.Time, mode queueMode) bool {
	size := 0
	if mode == queueFrame {
		size = msg.size() + outboundOverhead
	}

	s.mu.Lock()

	if mode == queueFrame && s.queuedBytes >= s.srv.opts.QueueBytes {
		s.mu.Unlock()
		s.end(errLagged)

		return false
	}

	s.queue = append(s.queue, outbound{msg: msg, at: now, size: size, final: mode == queueFinal})
	s.queuedBytes += size
	s.mu.Unlock()

	select {
	case s.ready <- struct{}{}:
	default: // The writer is already signalled.
	}

	return true
}

// buffered returns the bytes charged for the session's unwritten messages.
func (s *session) buffered() int {
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.queuedBytes
}

// serve writes the session's queue to its stream until the session ends, and returns the status
// the stream ends with. Only the stream's handler calls it, so it is the stream's only writer:
// writes keep queue order and none follows its return.
func (s *session) serve(send func(*Message) error) error {
	for {
		select {
		case <-s.ctx.Done():
			return endError(s.ctx)
		case <-s.ready:
			if err := s.writeQueued(send); err != nil {
				return err
			}
		}
	}
}

// writeQueued writes every waiting message, oldest first, releasing each one's charge once
// written. It stops at a failed write, or once the session is cancelled, leaving the rest
// unwritten.
func (s *session) writeQueued(send func(*Message) error) error {
	s.mu.Lock()
	batch := s.queue
	s.queue = s.spare[:0]
	s.spare = nil
	s.mu.Unlock()

	defer func() {
		// Drop the references to the frames, which are otherwise kept until the slot is reused.
		clear(batch)

		s.mu.Lock()
		s.spare = batch[:0]
		s.mu.Unlock()
	}()

	for i := range batch {
		out := &batch[i]

		if s.ctx.Err() != nil { // Superseded, lagged, or closed.
			return endError(s.ctx)
		}

		if out.final {
			// Everything the shard had for the client is written: the session ends here, as one
			// whose shard is stopping.
			s.end(errClosing)

			return endError(s.ctx)
		}

		if err := s.write(send, out); err != nil {
			return err
		}

		s.mu.Lock()
		s.queuedBytes -= out.size
		s.mu.Unlock()
	}

	return nil
}

// write sends one message. A write still pending Options.LagLimit after its message was queued
// ends the session as lagged, and a write that a cancelled session has been in for
// Options.TeardownGrace is forced to fail. The writer drains oldest first and times each write
// from its message's enqueue, so the oldest unwritten message always carries the deadline.
func (s *session) write(send func(*Message) error, out *outbound) error {
	now := time.Now()

	s.lagged.Reset(s.srv.opts.LagLimit - now.Sub(out.at))
	defer s.lagged.Stop()

	s.writing.Store(now.UnixNano())
	defer s.writing.Store(0)

	if err := send(&out.msg); err != nil {
		if s.ctx.Err() != nil {
			return endError(s.ctx)
		}

		return fmt.Errorf("transport: write to a session stream: %w", err)
	}

	return nil
}

// blockedSince returns when the write the session is in began, or the zero time between writes.
func (s *session) blockedSince() time.Time {
	if at := s.writing.Load(); at != 0 {
		return time.Unix(0, at)
	}

	return time.Time{}
}

// endError is the status a cancelled session's handler returns.
func endError(ctx context.Context) error {
	switch cause := context.Cause(ctx); {
	case errors.Is(cause, errSuperseded):
		return connect.NewError(connect.CodeAborted, cause)
	case errors.Is(cause, errLagged), errors.Is(cause, errStalled), errors.Is(cause, errClosing):
		return connect.NewError(connect.CodeUnavailable, cause)
	case errors.Is(cause, errFlooded), errors.Is(cause, errOversized):
		return connect.NewError(connect.CodeResourceExhausted, cause)
	case errors.Is(cause, errClientGone):
		return nil
	case !errors.Is(ctx.Err(), context.Canceled):
		return connect.NewError(connect.CodeCanceled, fmt.Errorf("stream cancelled: %w", ctx.Err()))
	default:
		return nil
	}
}
