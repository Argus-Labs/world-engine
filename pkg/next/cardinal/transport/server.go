package transport

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"connectrpc.com/authn"
	"connectrpc.com/connect"
	"connectrpc.com/validate"
	"github.com/rs/zerolog"
	"google.golang.org/protobuf/proto"

	"github.com/argus-labs/world-engine/pkg/next/cardinal"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/replica"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/wire"
	cardinalv2 "github.com/argus-labs/world-engine/proto/gen/go/worldengine/cardinal/v2"
	"github.com/argus-labs/world-engine/proto/gen/go/worldengine/cardinal/v2/cardinalv2connect"
)

// Defaults for the zero Options.
const (
	// DefaultQueueBytes bounds the unwritten messages one session may hold, in encoded bytes plus
	// a fixed charge each. It is a memory guard, not the lag signal: a reader that stopped
	// normally ends by DefaultLagLimit first.
	DefaultQueueBytes = 4 << 20
	// DefaultLagLimit is how long a message may wait, queued or mid-write, before its session
	// ends as lagged.
	DefaultLagLimit = 5 * time.Second
	// DefaultTeardownGrace is how long a cancelled session may stay blocked in one write, and how
	// long a handler that has returned or refused its client may take to finish its stream, before
	// the response is forced closed.
	DefaultTeardownGrace = time.Second
	// DefaultCommandRate and DefaultCommandBurst are the per-identity command rate limit: a
	// sustained rate per second, and how many commands may arrive at once.
	DefaultCommandRate  = 120
	DefaultCommandBurst = 240
	// DefaultMaxPending is how many commands of one session may wait for a tick before the
	// session is ended as flooding.
	DefaultMaxPending = 1024
	// DefaultDedupeWindow is how many of an identity's most recent command sequence numbers, and
	// their replies, the shard remembers.
	DefaultDedupeWindow = 128
	// DefaultRetention is how long the shard remembers the sequence numbers of an identity that
	// has no session.
	DefaultRetention = 10 * time.Minute
	// DefaultMaxMessageBytes is the largest message a client may send: a ClientMessage of Open, a
	// SubscribeRequest, a SendRequest. It bounds the message as it arrives and again once it is
	// inflated, so a small compressed body cannot make the shard hold more.
	//
	// It is the flow-control window net/http gives a stream of a server such as NewHTTPServer's,
	// 1 MiB: what a client may have on its way before the shard has read any of it. A message is
	// held whole to be decoded, and the limit keeps that to what the connection could already make
	// the shard buffer for the stream. The protocol has no cap of its own on a command's payload,
	// whose type the game decides, so this is that cap, and the most room the window leaves. The
	// shipped messages need far less: a hello is 53 bytes (a 32-byte schema hash and two
	// numbers), and a Send of 256 commands, as many as one may hold, of the largest command of
	// the Rampage port is 20 KiB, or 35 KiB in the JSON form, where a payload is base64.
	DefaultMaxMessageBytes = 1 << 20
	// compressMinBytes is the size below which a message is sent uncompressed even to a client
	// that accepts compression: most tick frames are small, and compressing each one costs more
	// than it saves.
	compressMinBytes = 1024
	// readHeaderTimeout bounds how long a connection may take to send its request headers.
	readHeaderTimeout = 10 * time.Second
	// connectionProbe is how long an HTTP/2 connection may be silent before it is pinged, how
	// long the ping may go unanswered, and how long a write to it may make no progress, before
	// the connection is closed.
	connectionProbe = 15 * time.Second
)

// Options configures a Server.
type Options struct {
	// Catalog is the shard's bound wire catalog: command bodies are decoded with its codecs, and
	// a client's hello is checked against it (wire.Catalog.AcceptsClient): the client's protocol
	// epoch must be the shard's, and its schema hash that of the shard's lock or of an ancestor
	// of it at that epoch. A client generated from a sibling of the shard's lock, or from a newer
	// revision of it, is refused. The catalog's schema hash is sent to the client, which may
	// compare it with its own.
	Catalog *wire.Catalog
	// Builder builds the baselines and frames the sessions are sent. The server calls it only
	// from the methods the tick loop calls.
	Builder *replica.Builder
	// Authenticator names the sender of every request.
	Authenticator Authenticator
	// StreamEpoch is the stream epoch sessions are told in the ServerHello.
	StreamEpoch uint64
	// TickRate is the shard's tick rate, which sessions are told and the rate limit is counted in.
	TickRate int
	// Notices makes the server feed the shard the session signals of [Module]. Set it when the
	// shard's manifest includes the module: see HasModule.
	Notices bool
	// Interest returns the interest of an identity's sessions. Nil means every session sees the
	// whole shard.
	Interest func(id cardinal.Identity) replica.Interest

	// QueueBytes, LagLimit and TeardownGrace are the lag policy. Zero means the default.
	QueueBytes    int
	LagLimit      time.Duration
	TeardownGrace time.Duration
	// CommandRate is how many commands per second an identity may send, sustained, and
	// CommandBurst how many it may send at once. Zero means the default; a negative rate turns
	// the limit off.
	CommandRate  float64
	CommandBurst int
	// MaxPending is how many commands of one session may wait for a tick. Zero means the default.
	MaxPending int
	// DedupeWindow is how many recent sequence numbers per identity are remembered with their
	// replies. Zero means the default.
	DedupeWindow int
	// Retention is how long an identity with no session is remembered. Zero means the default.
	Retention time.Duration
	// MaxMessageBytes is the largest message a client may send, encoded and once inflated: see
	// DefaultMaxMessageBytes. A game whose commands are larger raises it. Zero means the default.
	MaxMessageBytes int

	// Interceptors are added to the session handlers before the validating interceptor.
	Interceptors []connect.Interceptor
	// Log receives the server's own log lines. The zero value discards them.
	Log zerolog.Logger
}

func (o *Options) normalize() error {
	switch {
	case o.Catalog == nil:
		return errors.New("transport: no catalog")
	case o.Builder == nil:
		return errors.New("transport: no builder")
	case o.Authenticator == nil:
		return errors.New("transport: no authenticator")
	case o.TickRate <= 0:
		return errors.New("transport: no tick rate")
	}

	o.QueueBytes = orDefault(o.QueueBytes, DefaultQueueBytes)
	o.LagLimit = orDefault(o.LagLimit, DefaultLagLimit)
	o.TeardownGrace = orDefault(o.TeardownGrace, DefaultTeardownGrace)
	o.CommandBurst = orDefault(o.CommandBurst, DefaultCommandBurst)
	o.MaxPending = orDefault(o.MaxPending, DefaultMaxPending)
	o.DedupeWindow = orDefault(o.DedupeWindow, DefaultDedupeWindow)
	o.Retention = orDefault(o.Retention, DefaultRetention)
	o.MaxMessageBytes = orDefault(o.MaxMessageBytes, DefaultMaxMessageBytes)

	if o.CommandRate == 0 {
		o.CommandRate = DefaultCommandRate
	}

	return nil
}

func orDefault[T int | time.Duration](v, def T) T {
	if v <= 0 {
		return def
	}

	return v
}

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
	sessions map[cardinal.Identity]*session // Guarded by mu.
	// spaces names each remembered identity's sequence space: the reconnect token its sessions
	// are told. The tick loop holds the memory the token stands for, and forgets both together.
	spaces  map[cardinal.Identity]uint64 // Guarded by mu.
	inbox   []arrival                    // Guarded by mu.
	spare   []arrival                    // Guarded by mu.
	closing bool                         // Guarded by mu.

	serial   atomic.Uint64
	handlers sync.WaitGroup
	stats    counters

	tick tickSide
}

// New returns a server. Mount its Handler on an HTTP server that speaks HTTP/2, such as the one
// NewHTTPServer returns, and drive it from the tick loop.
func New(opts Options) (*Server, error) {
	if err := opts.normalize(); err != nil {
		return nil, err
	}

	s := &Server{
		opts:     opts,
		sessions: make(map[cardinal.Identity]*session),
		spaces:   make(map[cardinal.Identity]uint64),
	}

	// A hello that cannot be encoded is found here, not by the first client.
	if _, err := s.hello(1); err != nil {
		return nil, err
	}

	s.tick.init(s)

	return s, nil
}

// hello returns the encoded ServerHello of a session that counts its commands in the sequence
// space the token names.
func (s *Server) hello(token uint64) ([]byte, error) {
	hash := s.opts.Catalog.SchemaHash()

	data, err := proto.Marshal(&cardinalv2.ServerMessage{Kind: &cardinalv2.ServerMessage_Hello{
		Hello: &cardinalv2.ServerHello{
			ProtocolEpoch:  s.opts.Catalog.Epoch(),
			SchemaHash:     hash[:],
			StreamEpoch:    s.opts.StreamEpoch,
			Status:         cardinalv2.HelloStatus_HELLO_STATUS_OK,
			TickRate:       uint32(s.opts.TickRate), //nolint:gosec // a tick rate is small and positive
			ReconnectToken: binary.BigEndian.AppendUint64(nil, token),
		},
	}})
	if err != nil {
		return nil, fmt.Errorf("transport: encode the hello: %w", err)
	}

	return data, nil
}

// newToken returns a reconnect token no session of this process has been told: 64 random bits, and
// never zero, which the tick loop reads as "no sequence space yet".
func newToken() uint64 {
	var raw [8]byte

	for {
		// crypto/rand.Read does not fail.
		_, _ = rand.Read(raw[:])

		if token := binary.BigEndian.Uint64(raw[:]); token != 0 {
			return token
		}
	}
}

// tokenIs reports whether a client's reconnect token names the sequence space.
func tokenIs(token []byte, space uint64) bool {
	return len(token) == 8 && binary.BigEndian.Uint64(token) == space
}

// NewHTTPServer returns an HTTP server for handler that speaks HTTP/1.1 and unencrypted HTTP/2,
// which the session streams need.
//
// A connection whose peer is gone without saying so, a phone that left its network, is found by
// HTTP/2 pings and closed, which ends its sessions. The lag policy alone would not: it ends the
// session, and the connection under it would stay.
func NewHTTPServer(handler http.Handler) *http.Server {
	return &http.Server{
		Handler:           handler,
		ReadHeaderTimeout: readHeaderTimeout,
		Protocols:         h2cProtocols(),
		HTTP2: &http.HTTP2Config{
			SendPingTimeout:  connectionProbe,
			PingTimeout:      connectionProbe,
			WriteByteTimeout: connectionProbe,
		},
	}
}

// Handler returns the path the session service is served under and its handler, with
// authentication in front of it. A Connect handler also serves gRPC and gRPC-Web.
func (s *Server) Handler() (string, http.Handler) {
	interceptors := append(append([]connect.Interceptor{}, s.opts.Interceptors...), validate.NewInterceptor())
	opts := []connect.HandlerOption{
		handlerCodecs(),
		connect.WithInterceptors(interceptors...),
		connect.WithCompressMinBytes(compressMinBytes),
		connect.WithReadMaxBytes(s.opts.MaxMessageBytes),
	}

	mux := http.NewServeMux()
	mux.Handle(cardinalv2connect.SessionServiceOpenProcedure, connect.NewBidiStreamHandler(
		cardinalv2connect.SessionServiceOpenProcedure, s.open, opts...,
	))
	mux.Handle(cardinalv2connect.SessionServiceSubscribeProcedure, connect.NewServerStreamHandler(
		cardinalv2connect.SessionServiceSubscribeProcedure, s.subscribe, opts...,
	))
	mux.Handle(cardinalv2connect.SessionServiceSendProcedure, connect.NewUnaryHandler(
		cardinalv2connect.SessionServiceSendProcedure, s.send, opts...,
	))

	authenticate := func(ctx context.Context, req *http.Request) (any, error) {
		id, err := s.opts.Authenticator.Authenticate(ctx, req)
		if err != nil {
			return nil, err
		}

		return id, nil
	}

	return "/" + cardinalv2connect.SessionServiceName + "/",
		withStreamWriteDeadline(authn.NewMiddleware(authenticate).Wrap(mux))
}

// -------------------------------------------------------------------------------------------------
// Handlers
// -------------------------------------------------------------------------------------------------

// open serves SessionService.Open: one session as a bidirectional stream. The newest session
// wins: opening one while the identity already has a session replaces it, and the old one ends
// with CodeAborted ("superseded"). A session whose client falls behind ends with CodeUnavailable
// ("lagged").
func (s *Server) open(ctx context.Context, stream *connect.BidiStream[cardinalv2.ClientMessage, Message]) error {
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

	err = s.serve(ctx, hello, stream.Send, func(sess *session) {
		reading = make(chan struct{})

		s.handlers.Go(func() {
			defer close(reading)

			s.read(sess, stream)
		})
	})

	// The reader must be gone before the handler returns: Connect allows no Receive beside the end
	// of a stream. It is most likely waiting for a command, which the request's read deadline
	// releases it from.
	if reading != nil {
		if deadline := streamWriteDeadlineFromContext(ctx); deadline != nil && deadline.expireRead() {
			<-reading
		}
	}

	return err
}

// read hands a session's commands to the tick loop until its stream ends.
func (s *Server) read(sess *session, stream *connect.BidiStream[cardinalv2.ClientMessage, Message]) {
	for {
		msg, err := stream.Receive()
		if err != nil {
			switch {
			case errors.Is(err, io.EOF):
				// A client that only closes its sending half keeps its session: it reads on.
			case connect.CodeOf(err) == connect.CodeResourceExhausted:
				sess.end(errOversized)
			default:
				sess.end(errClientGone)
			}

			return
		}

		cmd := msg.GetCommand()
		if cmd == nil {
			continue // A second hello, or a kind this build does not know.
		}

		if !s.arrive(sess, cmd) {
			return
		}
	}
}

// subscribe serves SessionService.Subscribe: the same session for a client that cannot send on a
// stream it reads. Its commands arrive through Send.
func (s *Server) subscribe(
	ctx context.Context, req *connect.Request[cardinalv2.SubscribeRequest], stream *connect.ServerStream[Message],
) error {
	defer s.leave(ctx)

	return s.serve(ctx, req.Msg.GetHello(), stream.Send, func(*session) {})
}

// leave tells the stream's deadline that its handler is returning: Connect writes the stream's end
// next, and a client that does not read must not be able to hold the handler in that write.
func (s *Server) leave(ctx context.Context) {
	if deadline := streamWriteDeadlineFromContext(ctx); deadline != nil {
		deadline.leave(s.opts.TeardownGrace)
	}
}

// send serves SessionService.Send: commands for the caller's open session.
func (s *Server) send(
	ctx context.Context, req *connect.Request[cardinalv2.SendRequest],
) (*connect.Response[cardinalv2.SendResponse], error) {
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
	if token := req.Msg.GetReconnectToken(); len(token) != 0 && !tokenIs(token, sess.space) {
		return nil, connect.NewError(connect.CodeFailedPrecondition, errOtherSpace)
	}

	for _, cmd := range req.Msg.GetCommands() {
		if !s.arrive(sess, cmd) {
			return nil, endError(sess.ctx)
		}
	}

	return connect.NewResponse(&cardinalv2.SendResponse{}), nil
}

// serve runs one session from its hello to its end, on the handler's goroutine.
func (s *Server) serve(
	ctx context.Context, hello *cardinalv2.ClientHello, send func(*Message) error, started func(*session),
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
		stop := context.AfterFunc(sess.ctx, func() {
			deadline.expireWrites(s.opts.TeardownGrace, sess.blockedSince)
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

	started(sess)

	return sess.serve(send)
}

// refuse answers a client the shard cannot serve: an UPDATE_REQUIRED hello that says why, and the
// end of the stream.
func (s *Server) refuse(send func(*Message) error, hello *cardinalv2.ClientHello) error {
	hash := s.opts.Catalog.SchemaHash()

	data, err := proto.Marshal(&cardinalv2.ServerMessage{Kind: &cardinalv2.ServerMessage_Hello{
		Hello: &cardinalv2.ServerHello{
			ProtocolEpoch: s.opts.Catalog.Epoch(),
			SchemaHash:    hash[:],
			StreamEpoch:   s.opts.StreamEpoch,
			Status:        cardinalv2.HelloStatus_HELLO_STATUS_UPDATE_REQUIRED,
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
func refusal(catalog *wire.Catalog, hello *cardinalv2.ClientHello) string {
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
			"the client's schema hash %x is not that of the shard's cardinal.lock (%x) or of a lock it descends "+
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
func (s *Server) register(sess *session, hello *cardinalv2.ClientHello) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.closing {
		return connect.NewError(connect.CodeUnavailable, errClosing)
	}

	sess.space = s.spaceFor(sess.identity, hello)

	data, err := s.hello(sess.space)
	if err != nil {
		return connect.NewError(connect.CodeInternal, err)
	}

	sess.enqueue(Message{Data: data}, time.Now(), queueOpening)

	if previous, ok := s.sessions[sess.identity]; ok {
		previous.end(errSuperseded)
	}

	s.sessions[sess.identity] = sess
	s.inbox = append(s.inbox, arrival{kind: arrivalOpen, sess: sess})
	s.handlers.Add(1)
	s.stats.opened.Add(1)

	return nil
}

// spaceFor returns the sequence space a session of id that opened with hello counts its commands
// in. The caller holds s.mu.
//
//   - A client that names the space its identity has, with the stream epoch it was told it in,
//     goes on in it: the shard still remembers its recent numbers.
//   - Any other client that sends the token field gets a new space. It has just started and holds
//     no token, or holds one of a space the shard has forgotten or given up to another instance.
//     What the identity's space before it remembered is dropped when the tick loop sees the
//     session.
//   - A client from before the token, which does not send the field, goes on in the space its
//     identity has, as it always did.
func (s *Server) spaceFor(id cardinal.Identity, hello *cardinalv2.ClientHello) uint64 {
	current, remembered := s.spaces[id]
	token := hello.GetReconnectToken() // nil when the client did not send the field.

	switch {
	case remembered && token == nil:
		return current
	case remembered && hello.GetStreamEpoch() == s.opts.StreamEpoch && tokenIs(token, current):
		return current
	}

	current = newToken()
	s.spaces[id] = current

	return current
}

// unregister removes sess unless a newer session has already replaced it, and tells the tick
// loop that the session is over.
func (s *Server) unregister(sess *session) {
	sess.end(errClientGone)

	s.mu.Lock()
	defer s.mu.Unlock()

	if s.sessions[sess.identity] == sess {
		delete(s.sessions, sess.identity)
	}

	s.inbox = append(s.inbox, arrival{kind: arrivalClose, sess: sess})
	s.stats.closed.Add(1)
	s.handlers.Done()
}

// arrive puts one command of a session in the inbox. It reports false when the session has ended,
// which a session with too many commands waiting does here.
func (s *Server) arrive(sess *session, cmd *cardinalv2.Command) bool {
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
// and a second after ctx ends: a cut-off session's blocked write is forced to fail after the
// grace.
//
// Call it when the tick loop has stopped, and shut the HTTP server down after it.
func (s *Server) Shutdown(ctx context.Context) error {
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

	// Out of time: cut the sessions off, which the write deadline enforces on blocked writers.
	s.mu.Lock()
	for _, sess := range s.sessions {
		sess.end(errClosing)
	}
	s.mu.Unlock()

	select {
	case <-done:
		return nil
	case <-time.After(s.opts.TeardownGrace + time.Second):
		return fmt.Errorf("transport: sessions are still open after the shutdown deadline: %w", ctx.Err())
	}
}
