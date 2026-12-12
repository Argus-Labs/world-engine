package host

import (
	"context"
	"crypto/subtle"
	"errors"
	"fmt"
	"net"
	"net/http"
	"time"

	"connectrpc.com/authn"
	"connectrpc.com/connect"
	"connectrpc.com/validate"

	"github.com/argus-labs/world-engine/pkg/next/cardinal/transport"
	"github.com/argus-labs/world-engine/proto/gen/go/worldengine/cardinal/v2/cardinalv2connect"
)

// Defaults of the debug service's options.
const (
	// DefaultDebugListen is the address the debug service listens on when none is configured:
	// the loopback interface, so that nothing off the machine reaches it, on the port after
	// DefaultListen's, so that the two ports of a shard sit side by side.
	DefaultDebugListen = "127.0.0.1:5001"
	// DefaultDebugStateLimit is the most one GetState may render, in bytes: 16 MiB. Rendering
	// runs between two ticks, on the tick loop's goroutine, so the limit is also what bounds how
	// long one request holds the loop; a state of that size takes tens of milliseconds to render,
	// a tick interval or so. A larger state is read in parts, a few types at a time.
	DefaultDebugStateLimit = 16 << 20
)

// errStateTooLarge reports a GetState whose state is larger than Options.DebugStateLimit.
var errStateTooLarge = errors.New("host: the state is larger than the debug service's limit")

// normalizeDebug fills in the debug service's defaults and refuses a debug listener that is not on
// the loopback interface and has no token: whoever reaches it could pause the shard and read all
// of its state.
func (o *Options) normalizeDebug() error {
	if !o.Debug {
		return nil
	}

	if o.DebugListen == "" {
		o.DebugListen = DefaultDebugListen
	}

	if o.DebugStateLimit <= 0 {
		o.DebugStateLimit = DefaultDebugStateLimit
	}

	loopback, err := isLoopback(o.DebugListen)
	if err != nil {
		return err
	}

	if !loopback && o.DebugToken == "" {
		return fmt.Errorf(
			"host: the debug service would listen on %s, which is not a loopback address, and has no token: "+
				"set CARDINAL_DEBUG_TOKEN (Options.DebugToken) to a long random secret, or listen on 127.0.0.1",
			o.DebugListen,
		)
	}

	return nil
}

// isLoopback reports whether a listen address is on the loopback interface only: a loopback IP or
// "localhost". An empty host, an unspecified address and any other host name are not.
func isLoopback(address string) (bool, error) {
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return false, fmt.Errorf("host: the debug listen address %q is not a host:port: %w", address, err)
	}

	if host == "localhost" {
		return true, nil
	}

	ip := net.ParseIP(host)

	return ip != nil && ip.IsLoopback(), nil
}

// openDebug builds the debug service's server, when Options.Debug asks for it. The service is
// served on a listener of its own: the session listener, which players reach, never serves it.
func (h *Host) openDebug(interceptor connect.Interceptor) {
	if !h.opts.Debug {
		return
	}

	// The requests are bounded like the sessions' ones. The largest, a GetState that names types,
	// is far smaller.
	mux := http.NewServeMux()
	mux.Handle(cardinalv2connect.NewDebugServiceHandler(
		&debugService{host: h},
		connect.WithInterceptors(interceptor, validate.NewInterceptor()),
		connect.WithReadMaxBytes(transport.DefaultMaxMessageBytes),
	))

	var handler http.Handler = mux

	if token := []byte(h.opts.DebugToken); len(token) > 0 {
		// The token is checked before the request's body is read.
		handler = authn.NewMiddleware(func(_ context.Context, req *http.Request) (any, error) {
			got, ok := authn.BearerToken(req)
			if !ok || subtle.ConstantTimeCompare([]byte(got), token) != 1 {
				return nil, authn.Errorf("the debug service needs the operator's token (CARDINAL_DEBUG_TOKEN) " +
					"in an Authorization: Bearer header")
			}

			return nil, nil //nolint:nilnil // an operator has no identity of its own
		}).Wrap(mux)
	}

	h.debugServer = transport.NewHTTPServer(handler)
}

// listenDebug binds the debug service's listener, when there is a debug service.
func (h *Host) listenDebug() error {
	if h.debugServer == nil {
		return nil
	}

	listener, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", h.opts.DebugListen)
	if err != nil {
		return fmt.Errorf("host: the debug service cannot listen on %s: %w", h.opts.DebugListen, err)
	}

	h.debugListener = listener

	// A name such as localhost may resolve to more than the loopback interface.
	if addr, ok := listener.Addr().(*net.TCPAddr); ok && !addr.IP.IsLoopback() && h.opts.DebugToken == "" {
		return fmt.Errorf("host: the debug service listens on %s, which is not a loopback address, and has no "+
			"token: set CARDINAL_DEBUG_TOKEN", addr)
	}

	if h.opts.DebugToken == "" {
		h.log.Warn().Str("debug_address", listener.Addr().String()).
			Msg("the debug service is served on the loopback interface with no token: anyone on this machine can use it")
	}

	return nil
}

// DebugAddr returns the address the debug service listens on, or nil when the host serves none.
func (h *Host) DebugAddr() net.Addr {
	if h.debugListener == nil {
		return nil
	}

	return h.debugListener.Addr()
}

// serveDebug serves the debug service until stopDebug. A debug service that stops by itself is
// logged and does not stop the shard: the game goes on without it.
func (h *Host) serveDebug() {
	if h.debugServer == nil {
		return
	}

	h.debugDone = make(chan struct{})

	go func() {
		defer close(h.debugDone)

		if err := h.debugServer.Serve(h.debugListener); err != nil && !errors.Is(err, http.ErrServerClosed) {
			h.log.Error().Err(err).Msg("the debug service stopped")
		}
	}()
}

// stopDebug shuts the debug service down once the tick loop has stopped, beside the rest of the
// shutdown and taking none of its time: a request waiting for a tick boundary is answered at once,
// with CodeUnavailable, and a connection still open after within, such as a request that never
// finishes arriving, is closed. It returns the function that waits until the service is down.
// Nothing about the debug service fails a shutdown: a connection it had to close is logged.
func (h *Host) stopDebug(within time.Duration) func() {
	if h.debugServer == nil || h.debugDone == nil {
		return func() {}
	}

	stopped := make(chan struct{})

	go func() {
		defer close(stopped)

		ctx, cancel := context.WithTimeout(context.Background(), within)
		defer cancel()

		if err := h.debugServer.Shutdown(ctx); err != nil {
			h.log.Warn().Err(errors.Join(err, h.debugServer.Close())).
				Msg("the debug service's connections were closed: a request was still open")
		}

		<-h.debugDone
	}()

	return func() { <-stopped }
}
