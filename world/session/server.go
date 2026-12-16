package session

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"connectrpc.com/connect"
	"connectrpc.com/validate"
	"github.com/rs/zerolog"
	"google.golang.org/protobuf/proto"

	worldv2 "github.com/argus-labs/world-engine/proto/gen/go/worldengine/world/v2"
	"github.com/argus-labs/world-engine/proto/gen/go/worldengine/world/v2/worldv2connect"
	"github.com/argus-labs/world-engine/world"
	worldsync "github.com/argus-labs/world-engine/world/sync"
	"github.com/argus-labs/world-engine/world/wire"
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
	// MinDedupeWindow is the fewest numbers of an identity a server may remember: the window of
	// the protocol, how far a client's sequence numbers may run ahead of its oldest command
	// without a reply (FRAME.md, "Stay inside the window"). A shard that remembered fewer could
	// answer EXPIRED to a client that keeps that rule, for a command it sends again on a new
	// session, so a server configured with fewer is refused.
	MinDedupeWindow = 128
	// DefaultDedupeWindow is how many of an identity's most recent command sequence numbers, and
	// their replies, the shard remembers.
	DefaultDedupeWindow = MinDedupeWindow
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
	// whose type the game decides, so this is that cap, and the most room the window leaves.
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
	Builder *worldsync.Builder
	// Authenticator names the sender of every request.
	Authenticator Authenticator
	// StreamEpoch is the stream epoch sessions are told in the ServerHello.
	StreamEpoch uint64
	// History names the journal the shard's sequence spaces are numbered in: the number a host
	// draws when it starts a journal from nothing. It is part of every reconnect token, so that
	// the token of a journal that was wiped and started again names no space of the new one.
	// Zero is for a shard with no journal: the server then draws a number of its own, so that no
	// token of one process means anything to the next, which remembers nothing.
	History uint64
	// Memory is what the server remembers of its clients' commands. A host whose journal has
	// recovered the shard passes the memory it rebuilt meanwhile, and the server takes it over.
	// Nil means an empty one.
	Memory *Memory
	// ReserveSpaces returns a block of sequence space numbers, first to first+count-1, that no
	// earlier call has returned, in this process or in any before it on the same journal: a host
	// records the end of the block durably before it returns. The block starts at from or above
	// it: from is one more than the highest number Memory held when the server was made, which a
	// host whose record of the numbers is older than its journal would otherwise hand out again.
	// The server calls ReserveSpaces when it starts and whenever a block is used up, from the
	// handler of the session that needs a number, never from the tick loop. Nil means the numbers
	// are counted in memory, from above the highest Memory holds, which is right for a shard
	// whose memory does not outlive the process.
	ReserveSpaces func(from uint32) (first, count uint32, err error)
	// TickRate is the shard's tick rate, which sessions are told and the rate limit is counted in.
	TickRate int
	// Notices makes the server feed the shard the session signals of [Module]. Set it when the
	// shard's manifest includes the module: see HasModule.
	Notices bool
	// Interest returns the interest of an identity's sessions. Nil means every session sees the
	// whole shard.
	Interest func(id world.Identity) worldsync.Interest

	// MaxSessions caps distinct connected identities. Zero leaves the shard
	// uncapped. A new stream for a connected identity replaces its old one
	// even at capacity. Other arrivals receive CodeResourceExhausted.
	MaxSessions int

	// QueueBytes, LagLimit and TeardownGrace are the lag policy. Zero means the default.
	QueueBytes    int
	LagLimit      time.Duration
	TeardownGrace time.Duration
	// GoodbyeWait is how long the shard waits, after it has told a client that its session is
	// over, for the client to close its half of the stream: until then the shard ends nothing, so
	// that the client reads the reason on a stream that is whole (see farewell). A client that
	// answers closes its half at once; one that does not holds a stream, and no session, for this
	// long, or for TeardownGrace if that is shorter and the session ended with frames it had not
	// written or because the shard is stopping. Zero means the default, and a negative value that
	// the shard does not wait.
	GoodbyeWait time.Duration
	// GoodbyeWaiters is how many streams may wait for their clients after a goodbye at once. A
	// stream that finds no room is ended at once. Zero means the default.
	GoodbyeWaiters int
	// RefusalWait is how long a request whose caller the authenticator did not name may take to
	// arrive before it is refused all the same: a refusal is written once the client has sent
	// what it sends unasked, so that it reaches the client as a refusal and not as a broken
	// stream. A caller the shard cannot name holds a stream for at most this long and
	// TeardownGrace together. Zero means the default.
	RefusalWait time.Duration
	// CommandRate is how many commands per second an identity may send, sustained, and
	// CommandBurst how many it may send at once. Zero means the default; a negative rate turns
	// the limit off.
	CommandRate  float64
	CommandBurst int
	// MaxPending is how many commands of one session may wait for a tick. Zero means the default.
	MaxPending int
	// DedupeWindow is how many recent sequence numbers per identity are remembered with their
	// replies. Zero means the default. A window below MinDedupeWindow is refused.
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

func (o *Options) validate() error {
	switch {
	case o.MaxSessions < 0:
		return errors.New("transport: MaxSessions cannot be negative")
	case o.Catalog == nil:
		return errors.New("transport: no catalog")
	case o.Builder == nil:
		return errors.New("transport: no builder")
	case o.Authenticator == nil:
		return errors.New("transport: no authenticator")
	case o.TickRate <= 0:
		return errors.New("transport: no tick rate")
	case o.QueueBytes < 0:
		return errors.New("transport: QueueBytes cannot be negative")
	case o.LagLimit < 0:
		return errors.New("transport: LagLimit cannot be negative")
	case o.TeardownGrace < 0:
		return errors.New("transport: TeardownGrace cannot be negative")
	case o.RefusalWait < 0:
		return errors.New("transport: RefusalWait cannot be negative")
	case o.GoodbyeWaiters < 0:
		return errors.New("transport: GoodbyeWaiters cannot be negative")
	case math.IsNaN(o.CommandRate) || math.IsInf(o.CommandRate, 0):
		return errors.New("transport: CommandRate must be finite")
	case o.CommandBurst < 0:
		return errors.New("transport: CommandBurst cannot be negative")
	case o.MaxPending < 0 || o.MaxPending >= math.MaxInt32:
		return errors.New("transport: MaxPending must be between 0 and 2147483646")
	case o.DedupeWindow < 0:
		return errors.New("transport: DedupeWindow cannot be negative")
	case o.Retention < 0:
		return errors.New("transport: Retention cannot be negative")
	case o.MaxMessageBytes < 0 || o.MaxMessageBytes > math.MaxInt32:
		return errors.New("transport: MaxMessageBytes must be between 0 and 2147483647")
	}

	return nil
}

func (o *Options) normalize() error {
	if err := o.validate(); err != nil {
		return err
	}

	o.QueueBytes = orDefault(o.QueueBytes, DefaultQueueBytes)
	o.LagLimit = orDefault(o.LagLimit, DefaultLagLimit)
	o.TeardownGrace = orDefault(o.TeardownGrace, DefaultTeardownGrace)
	o.RefusalWait = orDefault(o.RefusalWait, DefaultRefusalWait)
	o.GoodbyeWaiters = orDefault(o.GoodbyeWaiters, DefaultGoodbyeWaiters)
	o.CommandBurst = orDefault(o.CommandBurst, DefaultCommandBurst)
	o.MaxPending = orDefault(o.MaxPending, DefaultMaxPending)
	o.DedupeWindow = orDefault(o.DedupeWindow, DefaultDedupeWindow)
	o.Retention = orDefault(o.Retention, DefaultRetention)
	o.MaxMessageBytes = orDefault(o.MaxMessageBytes, DefaultMaxMessageBytes)

	if o.DedupeWindow < MinDedupeWindow {
		return fmt.Errorf("transport: the dedupe window is %d numbers, and clients may have %d commands without "+
			"a reply (FRAME.md): a window below %d could answer EXPIRED to a client that keeps the protocol",
			o.DedupeWindow, MinDedupeWindow, MinDedupeWindow)
	}

	if o.Memory == nil {
		o.Memory = NewMemory(o.DedupeWindow)
	}

	// A server that was given no history has no journal behind it, and what it remembers ends
	// with the process. Its tokens must end with it too: a number that started at 1 again in the
	// next process would name a space there to a client that kept it from this one.
	journaled := o.History != 0

	if !journaled {
		o.History = processHistory()
	}

	if o.Memory.window != uint64(o.DedupeWindow) {
		return fmt.Errorf("transport: the memory keeps %d numbers of an identity, and the server is configured for %d",
			o.Memory.window, o.DedupeWindow)
	}

	// A history is a journal, and a journal's sequence spaces outlive the process: a number that
	// was counted again from the memory's highest could be one a client of the process before
	// still holds the token of, for a space no command of which got into the journal.
	if journaled && o.ReserveSpaces == nil {
		return errors.New("transport: Options.History names a journal, whose sequence space numbers " +
			"Options.ReserveSpaces must reserve")
	}

	if o.CommandRate == 0 {
		o.CommandRate = DefaultCommandRate
	}

	if o.GoodbyeWait == 0 {
		o.GoodbyeWait = DefaultGoodbyeWait
	}

	return nil
}

func orDefault[T int | time.Duration](v, def T) T {
	if v == 0 {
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
	nextSpace uint64    // Guarded by mu.
	endSpace  uint64    // Guarded by mu.
	inbox     []arrival // Guarded by mu.
	spare     []arrival // Guarded by mu.
	closing   bool      // Guarded by mu.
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
		opts:     opts,
		sessions: make(map[world.Identity]*session),
		spaces:   make(map[world.Identity]uint32),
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

// processHistory draws the history of a server with no journal: 64 random bits, and never zero.
func processHistory() uint64 {
	var raw [8]byte

	for {
		// crypto/rand.Read does not fail.
		_, _ = rand.Read(raw[:])

		if history := binary.BigEndian.Uint64(raw[:]); history != 0 {
			return history
		}
	}
}

// tokenLen is the length of a reconnect token: the journal's history and the number of the
// sequence space.
const tokenLen = 8 + 4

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
	var (
		reading  chan struct{}
		stopDrop func() bool
	)

	body := receivedFromContext(ctx)

	err = s.serve(ctx, hello, stream.Send, func(sess *session) <-chan struct{} {
		reading = make(chan struct{})

		// From the session's end on, what the client sends is read and dropped, up to a bound.
		if body != nil {
			stopDrop = context.AfterFunc(sess.ctx, func() { body.stopAfter(s.dropBytes()) })
		}

		s.handlers.Go(func() {
			defer close(reading)

			s.read(sess, stream)
		})

		return reading
	})

	if stopDrop != nil {
		stopDrop()
	}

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

// leave tells the stream's deadline that its handler is returning: Connect writes the stream's end
// next, and a client that does not read must not be able to hold the handler in that write.
func (s *Server) leave(ctx context.Context) {
	if deadline := streamWriteDeadlineFromContext(ctx); deadline != nil {
		deadline.leave(s.opts.TeardownGrace)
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

	clientDone := started(sess)

	err := sess.serve(send)

	// The session is over, whatever becomes of its stream: it leaves the registry and the tick
	// loop now, and not when the handler returns, which may be a while. A client that answers a
	// goodbye is told why first, and its half of the stream is waited for.
	s.retire(sess)
	s.farewell(ctx, sess, send, clientDone)

	return err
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

	s.sessions[sess.identity] = sess
	s.inbox = append(s.inbox, arrival{kind: arrivalOpen, sess: sess})
	s.handlers.Add(1)
	s.stats.opened.Add(1)
	s.mu.Unlock()

	if previous != nil {
		previous.end(errSuperseded)
	}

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

	// Out of time: cut the sessions off, which the write deadline enforces on blocked writers,
	// and the streams that wait for their clients after a goodbye.
	s.mu.Lock()
	for _, sess := range s.sessions {
		sess.end(errClosing)
	}
	s.mu.Unlock()

	s.byes.cutOff()

	timer := time.NewTimer(s.opts.TeardownGrace + time.Second)
	defer timer.Stop()

	select {
	case <-done:
		return nil
	case <-timer.C:
		return fmt.Errorf("transport: sessions are still open after the shutdown deadline: %w", ctx.Err())
	}
}
