package session

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"connectrpc.com/connect"
	"connectrpc.com/validate"
	"google.golang.org/protobuf/proto"

	worldv2 "github.com/argus-labs/world-engine/proto/gen/go/worldengine/world/v2"
	"github.com/argus-labs/world-engine/proto/gen/go/worldengine/world/v2/worldv2connect"
	"github.com/argus-labs/world-engine/world"
	"github.com/argus-labs/world-engine/world/wire"
)

// Server is the session service of one shard: the streams of its connected clients on one side,
// and on the other the methods through which the tick loop takes their commands and hands back
// frames.
//
// The HTTP handlers run on their own goroutines. Poll, Inputs, Committed and Publish belong to
// the goroutine that ticks the shard, and are the only code that touches the builder.
type Server struct {
	opts Options

	// mu guards the registry of live sessions and the inbox, together: a session's place in the
	// registry and the position of its notices in the inbox are decided in one step, so the tick
	// loop sees sessions open and close in the order the registry did.
	mu       sync.Mutex
	sessions map[world.Identity]*session // Guarded by mu.
	// spaces names each remembered identity's sequence space: the reconnect token its sessions
	// are told. The tick loop holds the memory the token stands for, and forgets both together.
	spaces map[world.Identity]uint32 // Guarded by mu.
	// lowestSpace is one more than the highest sequence space the memory held when the server was
	// made: no number below it is ever handed out. The memory itself is the tick loop's from then
	// on, and no handler reads it.
	lowestSpace uint64
	// nextSpace is the next sequence space number to hand out and endSpace the one after the last
	// of the block it is in.
	nextSpace uint64                            // Guarded by mu.
	endSpace  uint64                            // Guarded by mu.
	inbox     []arrival                         // Guarded by mu.
	spare     []arrival                         // Guarded by mu.
	closing   bool                              // Guarded by mu.
	deadlines map[*streamWriteDeadline]struct{} // Guarded by mu.
	// shutdownGrace is installed by ShutdownWithGrace to clamp teardown during shutdown without
	// shortening normal-operation Options.TeardownGrace. Zero means use opts.TeardownGrace.
	shutdownGrace atomic.Int64
	// reserving serializes the calls of Options.ReserveSpaces.
	reserving sync.Mutex

	serial   atomic.Uint64
	handlers sync.WaitGroup
	stats    counters
	byes     goodbyes

	tick tickSide
}

// New returns a server. Mount its Handler on an HTTP server that speaks HTTP/2, such as the one
// NewHTTPServer returns, and drive it from the tick loop.
func New(opts Options) (*Server, error) {
	if err := opts.normalize(); err != nil {
		return nil, err
	}

	s := &Server{
		opts:      opts,
		sessions:  make(map[world.Identity]*session),
		spaces:    make(map[world.Identity]uint32),
		deadlines: make(map[*streamWriteDeadline]struct{}),
	}

	// A hello that cannot be encoded is found here, not by the first client.
	if _, err := s.hello(1); err != nil {
		return nil, err
	}

	// What the memory brought back from before this start is known to the handlers too: a client
	// that names one of these spaces can be told that it is still there.
	for id, st := range opts.Memory.senders {
		if st.space != 0 {
			s.spaces[id] = st.space
		}
	}

	s.lowestSpace = uint64(opts.Memory.top()) + 1

	// The recovery is over: whatever it could not read, the memory records this server's ticks.
	opts.Memory.unread = false

	if opts.ReserveSpaces == nil {
		s.nextSpace, s.endSpace = s.lowestSpace, MaxSpace+1
	} else if err := s.reserve(); err != nil {
		// A host that cannot number its sequence spaces is found here, not by the first client.
		return nil, err
	}

	s.tick.init(s)

	return s, nil
}

// reserve takes a new block of sequence space numbers from the host, unless another handler has
// done so since the caller found the last one used up. It may write to disk, so it runs with the
// registry unlocked.
func (s *Server) reserve() error {
	s.reserving.Lock()
	defer s.reserving.Unlock()

	s.mu.Lock()
	left := s.nextSpace < s.endSpace
	s.mu.Unlock()

	if left {
		return nil
	}

	if s.lowestSpace > MaxSpace {
		return errors.New("transport: reserve sequence spaces: the journal holds the last number there is")
	}

	first, count, err := s.opts.ReserveSpaces(uint32(s.lowestSpace))
	if err != nil {
		return fmt.Errorf("transport: reserve sequence spaces: %w", err)
	}

	// Never a number the memory already holds, whatever the host says: two client instances that
	// counted in one space would be answered with each other's replies.
	from, end := uint64(first), uint64(first)+uint64(count)
	from = max(from, s.lowestSpace)
	end = min(end, MaxSpace+1)

	if from >= end {
		return errors.New("transport: reserve sequence spaces: the host returned no number that is free")
	}

	s.mu.Lock()
	s.nextSpace, s.endSpace = from, end
	s.mu.Unlock()

	return nil
}

// Handler returns the path the session service is served under and its handler, with
// authentication in front of it: see identified. A Connect handler also serves gRPC and gRPC-Web.
func (s *Server) Handler() (string, http.Handler) {
	interceptors := append(append([]connect.Interceptor{}, s.opts.Interceptors...), validate.NewInterceptor())
	opts := []connect.HandlerOption{
		handlerCodecs(),
		connect.WithInterceptors(interceptors...),
		connect.WithCompressMinBytes(compressMinBytes),
		connect.WithReadMaxBytes(s.opts.MaxMessageBytes),
	}

	mux := http.NewServeMux()
	mux.Handle(worldv2connect.SessionServiceOpenProcedure, connect.NewBidiStreamHandler(
		worldv2connect.SessionServiceOpenProcedure, s.open, opts...,
	))
	mux.Handle(worldv2connect.SessionServiceSubscribeProcedure, connect.NewServerStreamHandler(
		worldv2connect.SessionServiceSubscribeProcedure, s.subscribe, opts...,
	))
	mux.Handle(worldv2connect.SessionServiceSendProcedure, connect.NewUnaryHandler(
		worldv2connect.SessionServiceSendProcedure, s.send, opts...,
	))

	return "/" + worldv2connect.SessionServiceName + "/",
		s.identified(withStreamWriteDeadline(countReceived(mux)))
}

// -------------------------------------------------------------------------------------------------
// Handlers
// -------------------------------------------------------------------------------------------------

// open serves SessionService.Open: one session as a bidirectional stream. The newest session
// wins: opening one while the identity already has a session replaces it, and the old one ends
// with CodeAborted ("superseded"). A session whose client falls behind ends with CodeUnavailable
// ("lagged").
func (s *Server) open(ctx context.Context, stream *connect.BidiStream[worldv2.ClientMessage, Message]) error {
	defer s.leave(ctx)

	first, err := stream.Receive()
	if err != nil {
		// A hello over Options.MaxMessageBytes keeps the code it was refused with.
		code := connect.CodeInvalidArgument
		if connect.CodeOf(err) == connect.CodeResourceExhausted {
			code = connect.CodeResourceExhausted
		}

		return connect.NewError(code, fmt.Errorf("no ClientHello: %w", err))
	}

	hello := first.GetHello()
	if hello == nil {
		return connect.NewError(connect.CodeInvalidArgument, errors.New("the first message must be a ClientHello"))
	}

	// The stream's commands are read beside its writer.
	var reading chan struct{}

	body := receivedFromContext(ctx)

	err = s.serve(ctx, hello, stream.Send, func(sess *session) <-chan struct{} {
		reading = make(chan struct{})

		// From the session's end on, what the client sends is read and dropped, up to a bound.
		if body != nil {
			context.AfterFunc(sess.ctx, func() { body.stopAfter(s.dropBytes()) })
		}

		s.handlers.Go(func() {
			defer close(reading)

			s.read(sess, stream)
		})

		return reading
	})

	// The reader must be gone before the handler returns: Connect allows no Receive beside the end
	// of a stream. Unless the client has already closed its half of the stream, it is waiting for
	// the client's next message, which the request's read deadline releases it from.
	if reading != nil {
		select {
		case <-reading:
		default:
			if deadline := streamWriteDeadlineFromContext(ctx); deadline != nil && deadline.expireRead() {
				<-reading
			} else if body != nil {
				_ = body.Close()

				<-reading
			}
		}
	}

	return err
}

// read hands a session's commands to the tick loop until the client's half of the stream ends,
// and says in sess.clientHalf how it did.
//
// It reads on when the session has ended: the shard may be waiting for the client to close its
// half (see farewell), and what the client sends until it has read the goodbye must find a
// stream that is open. What arrives then is dropped. It was sent to a session that is over: it
// is not counted against the session, never reaches the tick loop, and is not answered. Its
// bytes count, whatever they are: from the session's end on the request is read no further than
// Server.dropBytes (see open).
func (s *Server) read(sess *session, stream *connect.BidiStream[worldv2.ClientMessage, Message]) {
	for {
		msg, err := stream.Receive()
		if err != nil {
			switch {
			case errors.Is(err, io.EOF):
				// A client that only closes its sending half keeps its session: it reads on.
				sess.clientHalf.Store(halfClosed)
			case errors.Is(err, errOverrun):
				sess.clientHalf.Store(halfOverrun)
			case connect.CodeOf(err) == connect.CodeResourceExhausted:
				// A message over Options.MaxMessageBytes, which Connect has read off the stream
				// and dropped: the stream is whole, and its session over.
				sess.end(errOversized)

				continue
			default:
				sess.clientHalf.Store(halfBroken)
				sess.end(errClientGone)
			}

			return
		}

		// A message that is no command is a second hello, or a kind this build does not know: it
		// is dropped, as is a command that arrives after the session's end.
		if cmd := msg.GetCommand(); cmd != nil {
			s.arrive(sess, cmd)
		}
	}
}

// subscribe serves SessionService.Subscribe: the same session for a client that cannot send on a
// stream it reads. Its commands arrive through Send.
func (s *Server) subscribe(
	ctx context.Context, req *connect.Request[worldv2.SubscribeRequest], stream *connect.ServerStream[Message],
) error {
	defer s.leave(ctx)

	// The request ended before the session began: there is no half of the stream to wait for.
	return s.serve(ctx, req.Msg.GetHello(), stream.Send, func(*session) <-chan struct{} { return nil })
}

// teardownGrace returns the active write-teardown grace: the shutdown override once Shutdown
// installs a shorter one, otherwise Options.TeardownGrace.
func (s *Server) teardownGrace() time.Duration {
	if g := time.Duration(s.shutdownGrace.Load()); g > 0 {
		return g
	}

	return s.opts.TeardownGrace
}

// leave tells the stream's deadline that its handler is returning: Connect writes the stream's end
// next, and a client that does not read must not be able to hold the handler in that write.
func (s *Server) leave(ctx context.Context) {
	if deadline := streamWriteDeadlineFromContext(ctx); deadline != nil {
		deadline.leave(s.teardownGrace())
	}
}

// send serves SessionService.Send: commands for the caller's open session.
func (s *Server) send(
	ctx context.Context, req *connect.Request[worldv2.SendRequest],
) (*connect.Response[worldv2.SendResponse], error) {
	id, ok := IdentityFromContext(ctx)
	if !ok {
		return nil, connect.NewError(connect.CodeUnauthenticated, errors.New("no identity"))
	}

	s.mu.Lock()
	sess := s.sessions[id]
	s.mu.Unlock()

	if sess == nil {
		return nil, connect.NewError(connect.CodeFailedPrecondition, errors.New("the caller has no open session"))
	}

	// The session was found by identity alone. A caller that names its sequence space is refused
	// when the identity's session counts in another: it was replaced by another instance of its
	// identity, and its numbers are not that instance's.
	if token := req.Msg.GetReconnectToken(); len(token) != 0 && !s.tokenIs(token, sess.space) {
		return nil, connect.NewError(connect.CodeFailedPrecondition, errOtherSpace)
	}

	for _, cmd := range req.Msg.GetCommands() {
		if s.arrive(sess, cmd) {
			continue
		}

		// The session ended under the call: the status of its stream, or, for one whose client
		// ended it, that there is none.
		if err := endError(sess.ctx); err != nil {
			return nil, err
		}

		return nil, connect.NewError(connect.CodeFailedPrecondition, errors.New("the caller has no open session"))
	}

	return connect.NewResponse(&worldv2.SendResponse{}), nil
}

// serve runs one session from its hello to its end, on the handler's goroutine. started is
// called when the session is registered, and returns the channel that is closed when the client's
// half of the stream has ended: nil for a stream whose request was over before the session began.
func (s *Server) serve(
	ctx context.Context, hello *worldv2.ClientHello, send func(*Message) error,
	started func(*session) <-chan struct{},
) error {
	id, ok := IdentityFromContext(ctx)
	if !ok {
		return connect.NewError(connect.CodeUnauthenticated, errors.New("no identity"))
	}

	if !s.opts.Catalog.AcceptsClient(hello.GetProtocolEpoch(), hello.GetSchemaHash()) {
		s.stats.refused.Add(1)

		// The refusal is written with no session to watch its write, and nothing but the stream's
		// end comes after it: the handler is leaving from here.
		s.leave(ctx)

		return s.refuse(send, hello)
	}

	sess := s.newSession(ctx, id)
	defer sess.close()

	// Once the session is cancelled, for any reason, a write it is still in after a grace period
	// is forced to fail. Otherwise a client that stopped reading pins this handler in a
	// flow-controlled write forever. A session that is not stuck in a write is left to end by
	// itself, however long that takes a busy machine: forcing it would cost its client the status
	// that says why it ended. The write of that status is watched from the handler's return.
	if deadline := streamWriteDeadlineFromContext(ctx); deadline != nil {
		s.mu.Lock()
		s.deadlines[deadline] = struct{}{}
		s.mu.Unlock()

		defer func() {
			s.mu.Lock()
			delete(s.deadlines, deadline)
			s.mu.Unlock()
		}()

		stop := context.AfterFunc(sess.ctx, func() {
			deadline.expireWrites(s.teardownGrace(), sess.blockedSince)
		})
		defer stop()
	}

	// The hello goes out at once, so a client knows it was accepted without waiting for a tick
	// boundary, and a client library that waits for response headers is not held up. The
	// baseline follows from the tick loop.
	if err := s.register(sess, hello); err != nil {
		return err
	}

	defer s.unregister(sess)

	clientDone := started(sess)

	err := sess.serve(send)

	// The session is over, whatever becomes of its stream: it leaves the registry and the tick
	// loop now, and not when the handler returns, which may be a while. A client that answers a
	// goodbye is told why first, and its half of the stream is waited for.
	s.retire(sess)
	s.farewell(ctx, sess, send, clientDone)

	return err
}

// tokenLen is the length of a reconnect token: the journal's history and the number of the
// sequence space.
const tokenLen = 8 + 4

// hello returns the encoded ServerHello of a session that counts its commands in a sequence space.
func (s *Server) hello(space uint32) ([]byte, error) {
	hash := s.opts.Catalog.SchemaHash()

	data, err := proto.Marshal(&worldv2.ServerMessage{Kind: &worldv2.ServerMessage_Hello{
		Hello: &worldv2.ServerHello{
			ProtocolEpoch:  s.opts.Catalog.Epoch(),
			SchemaHash:     hash[:],
			StreamEpoch:    s.opts.StreamEpoch,
			Status:         worldv2.HelloStatus_HELLO_STATUS_OK,
			TickRate:       uint32(s.opts.TickRate), //nolint:gosec // a tick rate is small and positive
			ReconnectToken: s.token(space),
		},
	}})
	if err != nil {
		return nil, fmt.Errorf("transport: encode the hello: %w", err)
	}

	return data, nil
}

// token returns the reconnect token that names a sequence space. A space's number is never handed
// out twice in one history of a journal, and the history is in the token, so a token names one
// space for ever: after a restart too, which is what lets a client that kept it go on.
func (s *Server) token(space uint32) []byte {
	token := make([]byte, 0, tokenLen)
	token = binary.BigEndian.AppendUint64(token, s.opts.History)

	return binary.BigEndian.AppendUint32(token, space)
}

// tokenIs reports whether a client's reconnect token names the sequence space.
func (s *Server) tokenIs(token []byte, space uint32) bool {
	return len(token) == tokenLen &&
		binary.BigEndian.Uint64(token) == s.opts.History && binary.BigEndian.Uint32(token[8:]) == space
}

// refuse answers a client the shard cannot serve: an UPDATE_REQUIRED hello that says why, and the
// end of the stream.
func (s *Server) refuse(send func(*Message) error, hello *worldv2.ClientHello) error {
	hash := s.opts.Catalog.SchemaHash()

	data, err := proto.Marshal(&worldv2.ServerMessage{Kind: &worldv2.ServerMessage_Hello{
		Hello: &worldv2.ServerHello{
			ProtocolEpoch: s.opts.Catalog.Epoch(),
			SchemaHash:    hash[:],
			StreamEpoch:   s.opts.StreamEpoch,
			Status:        worldv2.HelloStatus_HELLO_STATUS_UPDATE_REQUIRED,
			Message:       refusal(s.opts.Catalog, hello),
			TickRate:      uint32(s.opts.TickRate), //nolint:gosec // a tick rate is small and positive
		},
	}})
	if err != nil {
		return connect.NewError(connect.CodeInternal, fmt.Errorf("encode the hello: %w", err))
	}

	if err := send(&Message{Data: data}); err != nil {
		return fmt.Errorf("transport: write to a session stream: %w", err)
	}

	return nil
}

// refusal says why the shard cannot serve the client of hello, which it refused.
//
// Inside one epoch the shard cannot tell a client of a sibling of its lock from one of a newer
// revision of it: it knows its own lock's history, and neither hash is in it. So that refusal
// names both, and the remedy of each.
func refusal(catalog *wire.Catalog, hello *worldv2.ClientHello) string {
	epoch, theirs := catalog.Epoch(), hello.GetProtocolEpoch()
	hash, ours := hello.GetSchemaHash(), catalog.SchemaHash()

	switch {
	case theirs < epoch:
		return fmt.Sprintf("the shard speaks protocol epoch %d and the client %d: update the client", epoch, theirs)
	case theirs > epoch:
		return fmt.Sprintf("the client speaks protocol epoch %d and the shard %d: "+
			"the client is newer than the shard; update the shard", theirs, epoch)
	case len(hash) != len(ours):
		return fmt.Sprintf(
			"the client's hello has no schema hash (it has %d bytes, and a hash has %d): "+
				"send the SchemaHash its generated code holds",
			len(hash), len(ours),
		)
	default:
		return fmt.Sprintf(
			"the client's schema hash %x is not that of the shard's world.lock (%x) or of a lock it descends "+
				"from at protocol epoch %d: the client was generated from a sibling of the shard's lock, which "+
				"may give the shard's type IDs to other types, or from a newer revision of it. Generate the "+
				"client from the shard's lock, or update the shard",
			hash[:6], ours[:6], epoch,
		)
	}
}

// register makes sess its identity's session, cancels the session it replaces, and tells the tick
// loop. It decides which sequence space the session's commands are counted in and queues the
// ServerHello that says so, as the session's first message: the tick loop learns of the session,
// and can queue its baseline, only from the inbox entry made here.
func (s *Server) register(sess *session, hello *worldv2.ClientHello) error {
	if token := hello.GetReconnectToken(); len(token) == tokenLen {
		sess.retryToken = [tokenLen]byte(token)
		sess.attempt = hello.GetReconnectAttempt()
	}

	s.mu.Lock()

	var (
		previous *session
		space    uint32
		isNew    bool
	)

	for {
		if s.closing {
			s.mu.Unlock()

			return connect.NewError(connect.CodeUnavailable, errClosing)
		}

		// Recheck after a reservation released the lock. A cancelled or
		// delayed handshake must not spend a space or end the active stream.
		if err := sess.ctx.Err(); err != nil {
			s.mu.Unlock()

			return connect.NewError(connect.CodeCanceled, err)
		}

		previous = s.sessions[sess.identity]
		if previous != nil && sess.attempt != 0 && sess.attempt <= previous.attempt &&
			sess.retryToken == previous.retryToken {
			s.mu.Unlock()

			return connect.NewError(connect.CodeAborted, errSuperseded)
		}

		if limit := s.opts.MaxSessions; limit > 0 && len(s.sessions) >= limit && previous == nil {
			s.stats.atCapacity.Add(1)
			s.mu.Unlock()

			return connect.NewError(connect.CodeResourceExhausted, errors.New("shard is at player capacity"))
		}

		var ok bool
		if space, isNew, ok = s.peekSpace(sess.identity, hello); ok {
			break
		}

		// The session needs a new space and the block of numbers is used up. The host records
		// the next block on disk, which is not done under the lock the tick loop takes too.
		s.mu.Unlock()

		if err := s.reserve(); err != nil {
			return connect.NewError(connect.CodeUnavailable, err)
		}

		s.mu.Lock()
	}

	data, err := s.hello(space)
	if err != nil {
		s.mu.Unlock()

		return connect.NewError(connect.CodeInternal, err)
	}

	sess.space = space

	if isNew {
		s.nextSpace++
		s.spaces[sess.identity] = space
	}

	// sess is not visible to any other goroutine until inserted into s.sessions and s.inbox below,
	// so seeding its hello directly avoids nesting sess.mu inside s.mu.
	sess.queue = append(sess.queue, outbound{msg: Message{Data: data}, at: time.Now()})
	sess.ready <- struct{}{}

	// Cancel the superseded session under s.mu before publishing sess into s.sessions and s.inbox.
	// That establishes a happens-before edge between previous.ctx cancellation and the tick loop's
	// Poll/attach of sess, so the old session cannot publish frames alongside its replacement.
	// session.end acquires neither s.mu nor sess.mu.
	if previous != nil {
		previous.end(errSuperseded)
	}

	s.sessions[sess.identity] = sess
	s.inbox = append(s.inbox, arrival{kind: arrivalOpen, sess: sess})
	s.handlers.Add(1)
	s.stats.opened.Add(1)
	s.mu.Unlock()

	return nil
}

// peekSpace returns the sequence space a session of id that opened with hello counts its commands
// in, and whether it allocates a new number from the reserved block. It reports ok == false when
// the session needs a new space and there is no number left to give it: the caller reserves more
// and asks again. The caller holds s.mu.
//
//   - A client that names the space its identity has goes on in it, whichever stream epoch it
//     names: the shard still remembers its recent numbers, in this process or, brought back by the
//     journal, from a process before this one.
//   - Any other client gets a new space. It has just started and holds no token, which it says
//     with the field empty or left out, or it holds one of a space the shard has forgotten, has
//     given up to another instance, or never made durable before it was restarted. What the
//     identity's space before it remembered is dropped when the tick loop sees the session.
//
// No two client instances of an identity ever count in one space. A number is handed out once,
// under this lock here and by ReserveSpaces across restarts, and it is told to the session it was
// handed out for and from then on only to a client that names it: the instance that was told it.
func (s *Server) peekSpace(id world.Identity, hello *worldv2.ClientHello) (uint32, bool, bool) {
	if current, known := s.spaces[id]; known && s.tokenIs(hello.GetReconnectToken(), current) {
		return current, false, true
	}

	if s.nextSpace >= s.endSpace {
		return 0, false, false
	}

	return uint32(s.nextSpace), true, true //nolint:gosec // below endSpace, which is at most MaxSpace+1
}

// retire ends sess, removes it from the registry unless a newer session has already replaced it,
// and tells the tick loop that the session is over. A session is retired once: its handler does it
// when the session ends, which may be some time before the handler returns.
func (s *Server) retire(sess *session) {
	sess.end(errClientGone)

	s.mu.Lock()
	defer s.mu.Unlock()

	if sess.retired {
		return
	}

	sess.retired = true

	if s.sessions[sess.identity] == sess {
		delete(s.sessions, sess.identity)
	}

	s.inbox = append(s.inbox, arrival{kind: arrivalClose, sess: sess})
	s.stats.closed.Add(1)
}

// unregister retires sess if it has not been, and counts its handler out: Shutdown waits for the
// handlers, and so for the streams that still wait for their clients after a goodbye.
func (s *Server) unregister(sess *session) {
	s.retire(sess)
	s.handlers.Done()
}

// arrive puts one command of a session in the inbox. It reports false when the session has ended,
// which a session with too many commands waiting does here.
func (s *Server) arrive(sess *session, cmd *worldv2.Command) bool {
	if sess.ctx.Err() != nil {
		return false
	}

	if int(sess.pending.Add(1)) > s.opts.MaxPending {
		sess.pending.Add(-1)
		sess.end(errFlooded)

		return false
	}

	s.mu.Lock()
	s.inbox = append(s.inbox, arrival{
		kind: arrivalCommand, sess: sess, seq: cmd.GetSeq(), typeID: cmd.GetTypeId(), payload: cmd.GetPayload(),
	})
	s.mu.Unlock()

	return true
}

// Sessions returns the number of open sessions.
func (s *Server) Sessions() int {
	s.mu.Lock()
	defer s.mu.Unlock()

	return len(s.sessions)
}

// Shutdown ends every session and waits for their handlers. New sessions are refused from the
// call on. What each session's queue holds is written first, so a client receives every frame of
// every tick the shard ran, in order, before its stream ends with CodeUnavailable; a session
// still writing when ctx ends is cut off. Shutdown returns at the latest Options.TeardownGrace
// plus a bounded cushion (up to a second) after ctx ends: a cut-off session's blocked write is
// forced to fail after the grace.
//
// Call it when the tick loop has stopped, and shut the HTTP server down after it.
func (s *Server) Shutdown(ctx context.Context) error {
	return s.ShutdownWithGrace(ctx, s.opts.TeardownGrace)
}

// ShutdownWithGrace is [Server.Shutdown] with a shutdown-only teardown grace. When grace is
// positive and shorter than Options.TeardownGrace, cut-off sessions and final stream writes use
// grace while normal-operation teardowns (such as supersede and lag) keep Options.TeardownGrace
// for the entire lifetime of the server.
func (s *Server) ShutdownWithGrace(ctx context.Context, grace time.Duration) error {
	if grace <= 0 || grace > s.opts.TeardownGrace {
		grace = s.opts.TeardownGrace
	}

	s.shutdownGrace.Store(int64(grace))

	s.mu.Lock()
	s.closing = true

	open := make([]*session, 0, len(s.sessions))
	for _, sess := range s.sessions {
		open = append(open, sess)
	}
	s.mu.Unlock()

	now := time.Now()
	for _, sess := range open {
		sess.enqueue(Message{}, now, queueFinal)
	}

	done := make(chan struct{})

	go func() {
		s.handlers.Wait()
		close(done)
	}()

	select {
	case <-done:
		return nil
	case <-ctx.Done():
	}

	// Out of time: cut the sessions off, which the write deadline enforces on blocked writers,
	// and the streams that wait for their clients after a goodbye. Also tighten any deadline
	// already armed with a longer normal-operation TeardownGrace.
	s.mu.Lock()
	for _, sess := range s.sessions {
		sess.end(errClosing)
	}

	deadlines := make([]*streamWriteDeadline, 0, len(s.deadlines))
	for d := range s.deadlines {
		deadlines = append(deadlines, d)
	}
	s.mu.Unlock()

	for _, d := range deadlines {
		d.shorten(grace)
	}

	s.byes.cutOff()

	// Keep at least a small scheduling cushion so tiny graces (e.g. 1 ms) leave room for HTTP/2
	// stream reset and handler unwind without reporting false shutdown timeouts.
	const minShutdownCushion = 100 * time.Millisecond

	cushion := min(max(grace, minShutdownCushion), time.Second)

	timer := time.NewTimer(grace + cushion)
	defer timer.Stop()

	select {
	case <-done:
		return nil
	case <-timer.C:
		return fmt.Errorf("transport: sessions are still open after the shutdown deadline: %w", ctx.Err())
	}
}
