package cardinal

import (
	"context"
	"net"
	"net/http"
	"sync"
	"time"

	"connectrpc.com/authn"
	"connectrpc.com/connect"
	"connectrpc.com/otelconnect"
	"connectrpc.com/validate"
	"github.com/argus-labs/world-engine/pkg/assert"
	"github.com/argus-labs/world-engine/pkg/micro"
	cardinalv1 "github.com/argus-labs/world-engine/proto/gen/go/worldengine/cardinal/v1"
	"github.com/argus-labs/world-engine/proto/gen/go/worldengine/cardinal/v1/cardinalv1connect"
	iscv1 "github.com/argus-labs/world-engine/proto/gen/go/worldengine/isc/v1"
	"github.com/rotisserie/eris"
	"github.com/rs/zerolog"
	semconv "go.opentelemetry.io/otel/semconv/v1.43.0"
	oteltrace "go.opentelemetry.io/otel/trace"
)

// service hosts the direct client-facing Cardinal service.
type service struct {
	world        *World
	server       *http.Server
	log          zerolog.Logger
	authMode     AuthMode
	argusAuthURL string
	argusAuth    *ArgusAuthenticator
	client       *micro.Client
	microService *micro.Service
	interShard   *interShard
	commands     map[string]struct{}
	subscribers  map[PlayerID]*streamSubscriber
	replyWaiters map[string]map[PlayerID][]chan *iscv1.Event // Event name -> player -> waiters
	mu           sync.RWMutex
}

var _ cardinalv1connect.CardinalServiceHandler = (*service)(nil)

// newService creates a new direct client-facing Cardinal service.
func newService(world *World, authMode AuthMode, argusAuthURL string) *service {
	return &service{
		world:        world,
		log:          world.tel.GetLogger("service"),
		authMode:     authMode,
		argusAuthURL: argusAuthURL,
		commands:     make(map[string]struct{}),
		subscribers:  make(map[PlayerID]*streamSubscriber),
		replyWaiters: make(map[string]map[PlayerID][]chan *iscv1.Event),
	}
}

// h2cProtocols enables HTTP/1.1 and unencrypted HTTP/2 (h2c), matching the
// previous h2c.NewHandler(mux, &http2.Server{}) behavior without the deprecated
// golang.org/x/net/http2/h2c package.
func h2cProtocols() *http.Protocols {
	p := new(http.Protocols)
	p.SetHTTP1(true)
	p.SetUnencryptedHTTP2(true)

	return p
}

func (s *service) init(address string) error {
	clientOpts := []micro.ClientOption{micro.WithLogger(s.world.tel.GetLogger("service"))}
	if cfg := s.world.options.NATSConfig; cfg != nil {
		clientOpts = append(clientOpts, micro.WithNATSConfig(*cfg))
	}

	client, err := micro.NewClient(clientOpts...)
	if err != nil {
		return eris.Wrap(err, "failed to initialize micro client")
	}

	s.client = client

	s.microService = micro.NewService(client, s.world.address, &s.world.tel)
	s.interShard = newInterShard(s.world.address, client, &s.world.commands, s.log)

	// Keep ping for now so health probers and external services can still probe "<addr>.ping".
	if err = s.microService.AddPing(); err != nil {
		return eris.Wrap(err, "failed to register ping handler")
	}

	if err := s.interShard.start(s.microService, s.commands); err != nil {
		return err
	}

	var authenticate func(context.Context, *http.Request) (any, error)

	switch s.authMode {
	case AuthModeArgus:
		authenticator, err := NewArgusAuthenticator(s.argusAuthURL, s.world.options.ArgusAuthGameID)
		if err != nil {
			return eris.Wrap(err, "failed to create argus authenticator")
		}

		s.argusAuth = authenticator
		authenticate = authenticator.Authenticate
	case AuthModeDev:
		authenticate = authenticatorDev{}.authenticate
	case AuthModeUndefined:
		fallthrough
	default:
		return eris.Errorf("invalid service auth mode: %s", s.authMode)
	}

	mux, err := s.newMux(authenticate)
	if err != nil {
		return err
	}

	s.server = newHTTPServer(address, mux)

	listener, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", address)
	if err != nil {
		return eris.Wrap(err, "failed to listen for service server")
	}

	go func() {
		if err := s.server.Serve(listener); err != nil && !eris.Is(err, http.ErrServerClosed) {
			s.log.Error().Err(err).Msg("service server error")
		}
	}()

	return nil
}

// A client can vanish without closing its connection: a phone leaves coverage, a frozen app keeps
// its socket. Cancelling its streams does not release their handlers, because each stream's reset
// has to be written to that same connection (see withStreamWriteDeadline). So the server closes an
// HTTP/2 connection that stops working, and every handler on it returns.
const (
	// connWriteTimeout closes a connection whose pending writes make no progress for this long.
	// Every byte written restarts it, so a slow reader that keeps reading is never closed by it. It
	// is twice a stream's own teardown (streamLagLimit + streamTeardownGrace), so a stream that lags
	// on a stalled connection is ended by its lag limit first, and its end can still reach a client
	// whose connection recovers.
	connWriteTimeout = 2 * (streamLagLimit + streamTeardownGrace)
	// connPingAfter is how long a connection may go without sending the server a frame before the
	// server pings it. A client that reads sends flow-control updates, so mostly idle connections
	// are pinged.
	connPingAfter = 10 * time.Second
	// connPingTimeout closes a connection that has not answered a ping for this long. The client's
	// HTTP/2 stack answers, not the game, and the server sends the ping ahead of its queued data, so
	// this covers several TCP retransmissions on a poor link. A dead idle client is kept connPingAfter +
	// connPingTimeout after its last frame.
	connPingTimeout = 20 * time.Second
)

// newHTTPServer returns the client-facing server for handler, before it serves.
func newHTTPServer(address string, handler http.Handler) *http.Server {
	return &http.Server{
		Addr:              address,
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
		Protocols:         h2cProtocols(),
		HTTP2: &http.HTTP2Config{
			WriteByteTimeout: connWriteTimeout,
			SendPingTimeout:  connPingAfter,
			PingTimeout:      connPingTimeout,
		},
	}
}

// compressMinBytes is the smallest response the Cardinal service compresses for a client that
// accepts gzip. Each message is compressed on its own, so gzip's fixed cost of about 20 bytes
// outweighs what it finds in a small one. On the sync prototype's frames under load (#1183), gzip
// made frames under 64 bytes 1.5 times larger and left those of 128 to 255 bytes the same size,
// while it shrank deltas of a few KiB by a third or more and baselines by three quarters.
const compressMinBytes = 256

// newMux returns the client-facing handler: the Cardinal service behind authenticate, plus the
// debug service when enabled.
func (s *service) newMux(authenticate authn.AuthFunc) (*http.ServeMux, error) {
	otelInterceptor, err := otelconnect.NewInterceptor()
	if err != nil {
		return nil, eris.Wrap(err, "failed to create otel interceptor")
	}

	validateInterceptor := validate.NewInterceptor()

	cardinalPath, cardinalHandler := cardinalv1connect.NewCardinalServiceHandler(
		s,
		connect.WithInterceptors(
			otelInterceptor,
			validateInterceptor,
		),
		connect.WithCompressMinBytes(compressMinBytes),
	)
	mux := http.NewServeMux()
	mux.Handle(cardinalPath, withStreamWriteDeadline(authn.NewMiddleware(authenticate).Wrap(cardinalHandler)))

	if err := s.mountDebugService(mux, otelInterceptor, validateInterceptor); err != nil {
		return nil, err
	}

	return mux, nil
}

func (s *service) mountDebugService(mux *http.ServeMux, interceptors ...connect.Interceptor) error {
	if s.world.debug == nil {
		return nil
	}

	if err := s.world.debug.finalizeCatalog(); err != nil {
		return eris.Wrap(err, "failed to finalize introspection catalog")
	}

	debugPath, debugHandler := cardinalv1connect.NewDebugServiceHandler(
		s.world.debug,
		connect.WithInterceptors(interceptors...),
	)
	mux.Handle(debugPath, debugHandler)
	s.log.Info().Msg("DebugService mounted on client-facing port (dev)")

	return nil
}

func (s *service) shutdown(ctx context.Context) error {
	// Before server.Shutdown: an open event stream holds it until ctx expires, and its error returns early.
	// Defer argusAuth.Close so it runs on every return path, including when an active request
	// stream exhausts the shutdown deadline and server.Shutdown returns early.
	if s.argusAuth != nil {
		defer s.argusAuth.Close()
	}

	if s.interShard != nil {
		s.interShard.stop(ctx)
	}

	if s.server != nil {
		if err := s.server.Shutdown(ctx); err != nil {
			return eris.Wrap(err, "failed to shutdown service server")
		}
	}

	if s.microService != nil {
		if err := s.microService.Close(); err != nil {
			return eris.Wrap(err, "failed to close micro service")
		}
	}

	if s.client != nil {
		s.client.Close()
	}

	return nil
}

func (s *service) registerCommandHandler(name string) {
	s.commands[name] = struct{}{}
}

// -------------------------------------------------------------------------------------------------
// Command handlers
// -------------------------------------------------------------------------------------------------

func (s *service) SendCommand(
	ctx context.Context,
	req *connect.Request[cardinalv1.SendCommandRequest],
) (*connect.Response[cardinalv1.SendCommandResponse], error) {
	select {
	case <-ctx.Done():
		return nil, connect.NewError(connect.CodeCanceled, eris.Wrap(ctx.Err(), "context cancelled"))
	default:
	}

	player := PlayerFromContext(ctx)
	assert.That(player != nil, "player should exist in authenticated request context")

	cmd := req.Msg.GetCommand()
	assert.That(cmd != nil, "command should have been validated")

	oteltrace.SpanFromContext(ctx).SetAttributes(
		semconv.EnduserID(player.ID), attrCommandName.String(cmd.GetName()))

	if micro.String(s.world.address) != micro.String(cmd.GetAddress()) {
		return nil, connect.NewError(connect.CodeInvalidArgument, eris.New("address doesn't match shard address"))
	}

	if err := s.world.commands.enqueue(ctx, cmd, playerSender(player.ID)); err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, eris.Wrap(err, "failed to enqueue command"))
	}

	return connect.NewResponse(&cardinalv1.SendCommandResponse{}), nil
}

func (s *service) SendCommandWithReply(
	ctx context.Context,
	req *connect.Request[cardinalv1.SendCommandWithReplyRequest],
) (*connect.Response[cardinalv1.SendCommandWithReplyResponse], error) {
	select {
	case <-ctx.Done():
		return nil, connect.NewError(connect.CodeCanceled, eris.Wrap(ctx.Err(), "context cancelled"))
	default:
	}

	player := PlayerFromContext(ctx)
	assert.That(player != nil, "player should exist in authenticated request context")

	cmd := req.Msg.GetCommand()
	assert.That(cmd != nil, "command should have been validated")

	span := oteltrace.SpanFromContext(ctx)
	span.SetAttributes(semconv.EnduserID(player.ID), attrCommandName.String(cmd.GetName()),
		attrEventName.String(req.Msg.GetEventName()))

	if micro.String(s.world.address) != micro.String(cmd.GetAddress()) {
		return nil, connect.NewError(connect.CodeInvalidArgument, eris.New("address doesn't match shard address"))
	}

	// Register the reply waiter before enqueuing the command. Enqueueing first opens a window
	// where a tick can drain the command, emit the reply, and find no waiter — dropping the
	// reply and deadlocking the client until its context times out.
	waiter := s.addReplyWaiter(player.ID, req.Msg.GetEventName())
	defer s.removeReplyWaiter(player.ID, req.Msg.GetEventName(), waiter)

	if err := s.world.commands.enqueue(ctx, cmd, playerSender(player.ID)); err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, eris.Wrap(err, "failed to enqueue command"))
	}

	span.AddEvent("command enqueued")

	select {
	case <-ctx.Done():
		return nil, connect.NewError(connect.CodeCanceled, eris.Wrap(ctx.Err(), "waiting for reply event"))
	case event := <-waiter:
		span.AddEvent("reply received")
		return connect.NewResponse(&cardinalv1.SendCommandWithReplyResponse{Event: event}), nil
	}
}

func (s *service) addReplyWaiter(playerID PlayerID, eventName string) chan *iscv1.Event {
	waiter := make(chan *iscv1.Event, 1)

	s.mu.Lock()
	defer s.mu.Unlock()

	byPlayer := s.replyWaiters[eventName]
	if byPlayer == nil {
		byPlayer = make(map[PlayerID][]chan *iscv1.Event)
		s.replyWaiters[eventName] = byPlayer
	}

	byPlayer[playerID] = append(byPlayer[playerID], waiter)

	return waiter
}

func (s *service) removeReplyWaiter(playerID PlayerID, eventName string, waiter chan *iscv1.Event) {
	s.mu.Lock()
	defer s.mu.Unlock()

	byPlayer := s.replyWaiters[eventName]

	waiters := byPlayer[playerID]
	for i, current := range waiters {
		if current == waiter {
			byPlayer[playerID] = append(waiters[:i], waiters[i+1:]...)
			break
		}
	}

	if len(byPlayer[playerID]) == 0 {
		delete(byPlayer, playerID)
	}

	if len(byPlayer) == 0 {
		delete(s.replyWaiters, eventName)
	}
}

// -------------------------------------------------------------------------------------------------
// ISC
// -------------------------------------------------------------------------------------------------

// drainInterShardCommands is a no-op when the service never connected to NATS, as in the DST harness.
func (s *service) drainInterShardCommands() {
	if s.interShard != nil {
		s.interShard.drain()
	}
}

func (s *service) publishInterShardCommand(ctx context.Context, evt eventRecord) error {
	p := evt.payload

	assert.That(p.address != nil, "inter shard command has nil address")
	assert.That(s.interShard != nil, "inter shard command published before the service started")

	s.interShard.enqueue(ctx, p.address, p.name, p.data)

	return nil
}
