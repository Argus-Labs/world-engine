package session

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"google.golang.org/protobuf/proto"

	worldv2 "github.com/argus-labs/world-engine/proto/gen/go/worldengine/world/v2"
	"github.com/argus-labs/world-engine/proto/gen/go/worldengine/world/v2/worldv2connect"
	"github.com/argus-labs/world-engine/world"
)

// -------------------------------------------------------------------------------------------------
// Goodbyes
// -------------------------------------------------------------------------------------------------

// A session the shard ends is told why by the status its stream ends with: "aborted" for one a
// newer session replaced, "resource exhausted" for one that flooded. A client acts on that: after
// either of those two it must not open a new stream by itself. But the status is the last thing on
// the stream, and over HTTP/2 a client can lose it. The shard ends a stream whose client is still
// sending; HTTP/2 makes it close the stream with RST_STREAM(NO_ERROR) behind the status, and
// answer what the client had on its way, which now arrives on a closed stream, with
// RST_STREAM(STREAM_CLOSED). A client that comes to that reset before it has read the status
// reports a broken connection, which is the one end every client answers by opening a new stream:
// .NET's HTTP/2 client did so for one replaced session in fourteen that was sending, and the
// session that came back replaced the one that had replaced it.
//
// It is what refuse.go removes for a caller refused at the start of its stream, where the shard
// can wait for the one message a client sends unasked. An established session's client may send
// for ever, so here the client has to help. The shard says goodbye: a message on the stream,
// while the stream is whole, that carries the reason. From then on the shard only reads the
// stream, and drops what it reads, until the client has closed its half or Options.GoodbyeWait
// has passed (Options.TeardownGrace for a client that had not read all the shard wrote: see
// goodbyeWait). Only then does it end the stream, with the status it always ended it with.
//
// Two things follow, and the first is the one a client's safety rests on:
//
//   - Until the wait is over the shard has sent nothing that ends or resets the stream, and
//     everything the client sends arrives on an open stream. No frame exists that an HTTP stack
//     could put in front of the goodbye. A client that reads the goodbye has the reason, whatever
//     its transport says afterwards, and stops sending: nothing of it can meet a closed stream
//     any more.
//   - A client that also closes its half lets the shard end early, and with no reset at all: a
//     stream whose both halves have ended is closed, not reset.
//
// The session itself is over when the goodbye is queued. It leaves the registry and the tick loop
// at once: a newer session of the identity is already in its place, no frame is built for it, and
// a command that arrives after the goodbye is read off the stream and dropped. It is not counted,
// not admitted and not remembered, so it never runs and is never answered. What waits is a
// stream and two goroutines.
//
// Every client is said goodbye to, and must answer by closing its half. One that does not holds
// its stream until the wait is over, and then gets the status, behind which the reset can come
// back for it: by then it should have long stopped sending. A stopping shard waits no longer than
// Options.TeardownGrace (see goodbyeWait).
//
// What a client can make the shard hold by not answering: one stream per identity, since an
// identity whose stream comes to wait releases the one it had waiting, and
// Options.GoodbyeWaiters streams in all, each for at most Options.GoodbyeWait and up to
// Server.dropBytes of what it sends from its session's end on, counted as it arrives. A stream
// that finds no room is ended at once, after its goodbye.

// Defaults for the zero Options.
const (
	// DefaultGoodbyeWait is how long the shard waits, after a goodbye, for the client to close
	// its half of the stream.
	DefaultGoodbyeWait = 5 * time.Second
	// DefaultGoodbyeWaiters is how many streams may wait for their clients after a goodbye at
	// once.
	DefaultGoodbyeWaiters = 1024
)

// goodbyeDropBytes is the flow-control window an HTTP/2 stream starts with here: more than a
// client that stops when it reads the goodbye can have on its way. See Server.dropBytes.
const goodbyeDropBytes = refusedRequestBytes

// errOverrun fails the reads of a stream whose client sent more, from its session's end on, than
// the shard reads and drops.
var errOverrun = errors.New("the client sent more after its session ended than the shard reads")

// dropBytes is how much is read and dropped of an Open stream from its session's end on, while
// the shard says goodbye and waits for the client's half to close: a window's worth, after the
// rest of the message the client may be in the middle of, which can be as large as
// Options.MaxMessageBytes. It is counted in the bytes the client sent, as they arrived: what a
// message decodes to says little of that, since a field that comes again replaces what came
// before.
func (s *Server) dropBytes() int64 {
	return goodbyeDropBytes + int64(s.opts.MaxMessageBytes)
}

// received counts what is read of an Open stream's request: the bytes its client sent, as they
// arrived. Once a limit is set, it reads no further than that and then fails with errOverrun.
type received struct {
	body  io.ReadCloser
	read  atomic.Int64
	limit atomic.Int64 // Zero while there is none.
}

type receivedKey struct{}

// countReceived counts the request of every Open stream (see received), for its handler to bound.
func countReceived(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == worldv2connect.SessionServiceOpenProcedure {
			body := &received{body: r.Body}
			r = r.WithContext(context.WithValue(r.Context(), receivedKey{}, body))
			r.Body = body
		}

		next.ServeHTTP(w, r)
	})
}

func receivedFromContext(ctx context.Context) *received {
	body, _ := ctx.Value(receivedKey{}).(*received)
	return body
}

// stopAfter lets n more bytes be read, from now on. Only the first call sets the limit.
func (r *received) stopAfter(n int64) {
	r.limit.CompareAndSwap(0, r.read.Load()+n)
}

func (r *received) Read(p []byte) (int, error) {
	if limit := r.limit.Load(); limit > 0 {
		left := limit - r.read.Load()
		if left <= 0 {
			return 0, errOverrun
		}

		p = p[:min(int64(len(p)), left)]
	}

	n, err := r.body.Read(p)
	r.read.Add(int64(n))

	return n, err
}

func (r *received) Close() error {
	return r.body.Close()
}

// How the client's half of a session's stream ended: session.clientHalf, whose zero value is a
// half that is still open.
const (
	// halfClosed: the client closed its half, and the stream is whole.
	halfClosed uint32 = iota + 1
	// halfBroken: the stream broke, or the client reset it.
	halfBroken
	// halfOverrun: the client sent more than is read of a stream that waits.
	halfOverrun
)

// GoodbyeStats count what became of the goodbyes a server said, since it started. They are
// cumulative.
type GoodbyeStats struct {
	// Said counts the sessions whose client was sent a goodbye, or was to be: the ends the shard
	// chose.
	Said uint64
	// Unwritten counts the goodbyes that could not be written: the stream had broken, or its
	// client did not read.
	Unwritten uint64
	// Answered counts the streams whose client closed its half after the goodbye, or had closed
	// it before: they ended with no reset. Gone counts the ones whose client reset its stream, or
	// lost it, instead.
	Answered uint64
	Gone     uint64
	// Unanswered counts the streams the shard ended after Options.GoodbyeWait with the client's
	// half still open: the client did not answer.
	Unanswered uint64
	// Cut counts the streams that were not waited for, or not to the end: no room among
	// Options.GoodbyeWaiters, another stream of the identity came to wait, the client sent more
	// than is read of a waiting stream, or the server's shutdown ran out of time.
	Cut uint64
	// Waiting is how many streams wait now.
	Waiting uint64
}

type goodbyeCounters struct {
	said, unwritten, answered, gone, unanswered, cut atomic.Uint64
}

// Goodbyes returns what became of the server's goodbyes. It may be called from any goroutine.
func (s *Server) Goodbyes() GoodbyeStats {
	c := &s.byes.counters

	s.byes.mu.Lock()
	waiting := len(s.byes.waiting)
	s.byes.mu.Unlock()

	return GoodbyeStats{
		Said: c.said.Load(), Unwritten: c.unwritten.Load(), Answered: c.answered.Load(), Gone: c.gone.Load(),
		Unanswered: c.unanswered.Load(), Cut: c.cut.Load(), Waiting: uint64(waiting),
	}
}

// goodbyes is the streams that wait for their clients after a goodbye.
type goodbyes struct {
	counters goodbyeCounters

	mu sync.Mutex
	// waiting holds, for each identity with a stream that waits, the channel whose closing
	// releases it.
	waiting map[world.Identity]chan struct{} // Guarded by mu.
	// cut is set once the server's shutdown has run out of time: nothing waits after that.
	cut bool // Guarded by mu.
}

// enter gives a stream of id room to wait, and returns the channel whose closing ends the wait
// early. It reports false when there is no room. An identity has one stream that waits: the one
// it had is released.
func (g *goodbyes) enter(id world.Identity, limit int) (chan struct{}, bool) {
	g.mu.Lock()
	defer g.mu.Unlock()

	if g.cut {
		return nil, false
	}

	if earlier, ok := g.waiting[id]; ok {
		close(earlier)
	} else if len(g.waiting) >= limit {
		return nil, false
	}

	if g.waiting == nil {
		g.waiting = make(map[world.Identity]chan struct{})
	}

	release := make(chan struct{})
	g.waiting[id] = release

	return release, true
}

// leave gives the room back, unless another stream of the identity has taken it.
func (g *goodbyes) leave(id world.Identity, release chan struct{}) {
	g.mu.Lock()
	defer g.mu.Unlock()

	if g.waiting[id] == release {
		delete(g.waiting, id)
	}
}

// cutOff releases every stream that waits, and lets none wait from now on.
func (g *goodbyes) cutOff() {
	g.mu.Lock()
	defer g.mu.Unlock()

	g.cut = true

	for id, release := range g.waiting {
		close(release)
		delete(g.waiting, id)
	}
}

// goodbyeFor returns the reason a client is told when its session ended with cause, and whether
// it is told one: only the ends the shard chose are said goodbye to.
func goodbyeFor(cause error) (worldv2.GoodbyeReason, bool) {
	switch {
	case errors.Is(cause, errSuperseded):
		return worldv2.GoodbyeReason_GOODBYE_REASON_REPLACED, true
	case errors.Is(cause, errFlooded), errors.Is(cause, errOversized):
		return worldv2.GoodbyeReason_GOODBYE_REASON_FLOODED, true
	case errors.Is(cause, errLagged):
		return worldv2.GoodbyeReason_GOODBYE_REASON_LAGGED, true
	case errors.Is(cause, errClosing):
		return worldv2.GoodbyeReason_GOODBYE_REASON_STOPPING, true
	default:
		// The client ended the stream, or the connection did: there is nobody to tell.
		return worldv2.GoodbyeReason_GOODBYE_REASON_UNSPECIFIED, false
	}
}

// farewell says goodbye to the client of a session that has ended, and waits for the client's
// half of the stream. The session's handler calls it when the session has left the registry, and
// ends the stream with the session's status when it returns.
//
// clientDone is closed when the client's half of the stream has ended, however it did; it is nil
// for a stream whose request was over before the session began (Subscribe), which is said goodbye
// to and waits for nothing.
func (s *Server) farewell(
	ctx context.Context, sess *session, send func(*Message) error, clientDone <-chan struct{},
) {
	cause := context.Cause(sess.ctx)

	reason, told := goodbyeFor(cause)
	if !told {
		return
	}

	counters := &s.byes.counters
	counters.said.Add(1)

	data, err := proto.Marshal(&worldv2.ServerMessage{Kind: &worldv2.ServerMessage_Goodbye{
		Goodbye: &worldv2.Goodbye{Reason: reason, Message: cause.Error()},
	}})
	if err != nil {
		// A reason and a text always encode.
		s.opts.Log.Error().Err(err).Msg("could not encode a goodbye")
		counters.unwritten.Add(1)

		return
	}

	// The write is watched like any write of the session: one that a client that does not read
	// holds for Options.TeardownGrace is forced to fail, and the stream is reset.
	if err := sess.write(send, &outbound{msg: Message{Data: data}, at: time.Now()}); err != nil {
		counters.unwritten.Add(1)

		return
	}

	// No further write happens until the handler returns and leave() arms the teardown deadline.
	if deadline := streamWriteDeadlineFromContext(ctx); deadline != nil {
		deadline.pause()
	}

	if clientDone == nil {
		return
	}

	select {
	case <-clientDone:
		// The client's half ended before the goodbye, or while it was written.
		counters.count(sess)

		return
	default:
	}

	waitFor := s.goodbyeWait(sess)
	if waitFor <= 0 {
		counters.cut.Add(1)

		return
	}

	release, ok := s.byes.enter(sess.identity, s.opts.GoodbyeWaiters)
	if !ok {
		counters.cut.Add(1)

		return
	}

	defer s.byes.leave(sess.identity, release)

	wait := time.NewTimer(waitFor)
	defer wait.Stop()

	select {
	case <-clientDone:
		counters.count(sess)
	case <-wait.C:
		counters.unanswered.Add(1)
	case <-release:
		counters.cut.Add(1)
	}
}

// goodbyeWait is how long the stream of sess waits for its client's half after the goodbye:
// Options.GoodbyeWait, or no longer than Options.TeardownGrace in two cases.
//
//   - A session that ended with frames it had not written. Such a client was not reading as fast
//     as the shard wrote, and may have stopped: its goodbye can only have fitted in what was left
//     of the stream's flow-control window, behind what it has not read. The shard treats it as it
//     treats a write that has not moved since the session ended, which it gives
//     Options.TeardownGrace. A client that reads answers well within that, and one that stopped
//     holds its stream no longer than a write to it that does not move.
//   - A session that ended because the shard is stopping (STOPPING). Its client may come back at
//     once, which is also what a client that lost the goodbye to a reset does: the wait protects
//     nothing a client acts on, and a longer one would only hold the shutdown, whose sessions'
//     share must also cover the lag limit and the teardown of a client that stopped reading.
func (s *Server) goodbyeWait(sess *session) time.Duration {
	wait := s.opts.GoodbyeWait
	if wait > 0 && (sess.buffered() > 0 || errors.Is(context.Cause(sess.ctx), errClosing)) {
		return min(wait, s.opts.TeardownGrace)
	}

	return wait
}

// count counts a stream whose client's half has ended, by how it ended.
func (c *goodbyeCounters) count(sess *session) {
	switch sess.clientHalf.Load() {
	case halfClosed:
		c.answered.Add(1)
	case halfOverrun:
		c.cut.Add(1)
	default:
		c.gone.Add(1)
	}
}

// String names the counters as a log line does.
func (g GoodbyeStats) String() string {
	return fmt.Sprintf("said=%d unwritten=%d answered=%d gone=%d unanswered=%d cut=%d waiting=%d",
		g.Said, g.Unwritten, g.Answered, g.Gone, g.Unanswered, g.Cut, g.Waiting)
}
