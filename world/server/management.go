package server

import (
	"context"
	"crypto/subtle"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"time"

	"connectrpc.com/authn"
	"connectrpc.com/connect"
	"connectrpc.com/validate"

	"github.com/argus-labs/world-engine/proto/gen/go/worldengine/world/v2/worldv2connect"
	"github.com/argus-labs/world-engine/world/session"
)

// Defaults of the management listener's and the debug service's options.
const (
	// DefaultManagementListen is the address the management listener listens on when none is
	// configured: the loopback interface, so that nothing off the machine reaches it, on the port
	// after DefaultListen's, so that the two ports of a shard sit side by side.
	DefaultManagementListen = "127.0.0.1:5001"
	// DefaultDebugStateLimit is the most one GetState may render, in bytes: 16 MiB. Rendering
	// runs between two ticks, on the tick loop's goroutine, so the limit is also what bounds how
	// long one request holds the loop; a state of that size takes tens of milliseconds to render,
	// a tick interval or so. A larger state is read in parts, a few types at a time.
	DefaultDebugStateLimit = 16 << 20
)

// errStateTooLarge reports a GetState whose state is larger than Options.DebugStateLimit.
var errStateTooLarge = errors.New("host: the state is larger than the debug service's limit")

// managed reports whether the host serves the management listener: whether it has an operator's
// service to put on it. Those are the debug service, when Options.Debug asks for it, and the link
// service, when a link in Options.Links is an OperableLink.
func (o *Options) managed() bool {
	return o.Debug || len(o.operable()) > 0
}

// normalizeManagement fills in the management listener's defaults and refuses one that is not on
// the loopback interface and has no token: whoever reaches it could pause the shard, read all of
// its state, or drop the messages its links hold.
func (o *Options) normalizeManagement() error {
	if o.DebugStateLimit < 0 {
		return errors.New("host: Options.DebugStateLimit cannot be negative")
	}

	if o.DebugStateLimit == 0 {
		o.DebugStateLimit = DefaultDebugStateLimit
	}

	if !o.managed() {
		return nil
	}

	if o.ManagementListen == "" {
		o.ManagementListen = DefaultManagementListen
	}

	loopback, err := isLoopback(o.ManagementListen)
	if err != nil {
		return err
	}

	if !loopback && o.ManagementToken == "" {
		return fmt.Errorf(
			"host: the management listener would listen on %s, which is not a loopback address, and has no "+
				"token: set WORLD_MANAGEMENT_TOKEN (Options.ManagementToken) to a long random secret, or "+
				"listen on 127.0.0.1",
			o.ManagementListen,
		)
	}

	return nil
}

// isLoopback reports whether a listen address is on the loopback interface only: a loopback IP or
// "localhost". An empty host, an unspecified address and any other host name are not.
func isLoopback(address string) (bool, error) {
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return false, fmt.Errorf("host: listen address %q is not a host:port: %w", address, err)
	}

	if strings.EqualFold(host, "localhost") {
		return true, nil
	}

	addr, err := netip.ParseAddr(host)

	return err == nil && addr.IsLoopback(), nil
}

// openManagement builds the management listener's server, with the operators' services the
// options ask for, when there is one. It is served on a listener of its own: the session
// listener, which players reach, never serves an operator's service.
func (h *Server) openManagement(interceptor connect.Interceptor) {
	if !h.opts.managed() {
		return
	}

	mux := http.NewServeMux()

	// The requests are bounded like the sessions' ones. The largest, a GetState that names types,
	// is far smaller.
	options := []connect.HandlerOption{
		connect.WithInterceptors(interceptor, validate.NewInterceptor()),
		connect.WithReadMaxBytes(session.DefaultMaxMessageBytes),
	}

	if h.opts.Debug {
		mux.Handle(worldv2connect.NewDebugServiceHandler(&debugService{host: h}, options...))
	}

	if links := h.opts.operable(); len(links) > 0 {
		mux.Handle(worldv2connect.NewLinkServiceHandler(&linkService{host: h, links: links}, options...))
	}

	var handler http.Handler = mux

	if token := []byte(h.opts.ManagementToken); len(token) > 0 {
		// The token is checked before the request's body is read, for every service on the
		// listener.
		handler = authn.NewMiddleware(func(_ context.Context, req *http.Request) (any, error) {
			got, ok := authn.BearerToken(req)
			if !ok || subtle.ConstantTimeCompare([]byte(got), token) != 1 {
				return nil, authn.Errorf("the management listener needs the operator's token " +
					"(WORLD_MANAGEMENT_TOKEN) in an Authorization: Bearer header")
			}

			return nil, nil //nolint:nilnil // an operator has no identity of its own
		}).Wrap(mux)
	}

	h.managementServer = session.NewHTTPServer(handler)
}

// listenManagement binds the management listener, when there is a management server.
func (h *Server) listenManagement() error {
	if h.managementServer == nil {
		return nil
	}

	listener, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", h.opts.ManagementListen)
	if err != nil {
		return fmt.Errorf("host: the management listener cannot listen on %s: %w", h.opts.ManagementListen, err)
	}

	h.managementListener = listener

	// A name such as localhost may resolve to more than the loopback interface.
	if addr, ok := listener.Addr().(*net.TCPAddr); ok && !addr.IP.IsLoopback() && h.opts.ManagementToken == "" {
		return fmt.Errorf("host: the management listener listens on %s, which is not a loopback address, and "+
			"has no token: set WORLD_MANAGEMENT_TOKEN", addr)
	}

	if h.opts.ManagementToken == "" {
		h.log.Warn().Str("management_address", listener.Addr().String()).
			Msg("the management listener is served on the loopback interface with no token: anyone on this " +
				"machine can use it")
	}

	return nil
}

// ManagementAddr returns the address the management listener listens on, or nil when the host
// serves none.
func (h *Server) ManagementAddr() net.Addr {
	if h.managementListener == nil {
		return nil
	}

	return h.managementListener.Addr()
}

// serveManagement serves the management listener until stopManagement. A management server that
// stops by itself is logged and does not stop the shard: the game goes on without it.
func (h *Server) serveManagement() {
	if h.managementServer == nil {
		return
	}

	h.managementDone = make(chan struct{})

	go func() {
		defer close(h.managementDone)

		err := h.managementServer.Serve(h.managementListener)
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			h.log.Error().Err(err).Msg("the management listener stopped")
		}
	}()
}

// stopManagement shuts the management server down once the tick loop has stopped, beside the rest
// of the shutdown and taking none of its time: a request waiting for a tick boundary is answered at
// once, with CodeUnavailable, and a connection still open after within, such as a request that
// never finishes arriving, is closed. It returns the function that waits until the server is down.
// Nothing about the management server fails a shutdown: a connection it had to close is logged.
func (h *Server) stopManagement(within time.Duration) func() {
	if h.managementServer == nil || h.managementDone == nil {
		return func() {}
	}

	stopped := make(chan struct{})

	go func() {
		defer close(stopped)

		ctx, cancel := context.WithTimeout(context.Background(), within)
		defer cancel()

		if err := h.managementServer.Shutdown(ctx); err != nil {
			h.log.Warn().Err(errors.Join(err, h.managementServer.Close())).
				Msg("the management listener's connections were closed: a request was still open")
		}

		<-h.managementDone
	}()

	return func() { <-stopped }
}
