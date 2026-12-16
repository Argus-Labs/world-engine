// Package edge is the local reverse proxy world start runs in-process: it routes
// localhost:8080/<project>/<instance>/... (and /<org>/<project>/<instance>/...) to that shard instance's host
// port, the same URL shape the chart's GKE HTTPRoute serves on a cluster.
package edge

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strings"
	"sync/atomic"
	"time"
)

// DefaultAddr is where world start listens: the one entry point to a local world.
const DefaultAddr = "127.0.0.1:8080"

// routeKey carries the resolved backend from ServeHTTP to the shared proxy's Rewrite.
type routeKey struct{}

// Edge routes by the leading /<project>/<instance> (or /<org>/<project>/<instance>) segments and
// strips them, like GKE's ReplacePrefixMatch.
type Edge struct {
	routes    atomic.Pointer[map[string]*url.URL] // RouteKey -> http://127.0.0.1:<port>
	transport *http.Transport
	proxy     *httputil.ReverseProxy
}

// New returns an Edge with an empty route table and an h2c transport to the shards.
func New() *Edge {
	t := &http.Transport{Protocols: new(http.Protocols)}
	t.Protocols.SetUnencryptedHTTP2(true) // leaving HTTP1 unset forces h2c, which is what shards speak

	e := &Edge{transport: t}
	e.SetRoutes(nil)
	// One proxy for every request: the backend and stripped path ride on the request
	// context in a small route descriptor, so no ReverseProxy is built per request.
	e.proxy = &httputil.ReverseProxy{
		Transport:     t,
		FlushInterval: -1, // flush every write so server streams are not buffered
		Rewrite: func(pr *httputil.ProxyRequest) {
			route, ok := pr.In.Context().Value(routeKey{}).(*resolvedRoute)
			if !ok {
				return // only ServeHTTP reaches this proxy, and it always sets the route
			}

			pr.SetURL(route.backend)
			// RawPath is cleared deliberately: the stripped path comes from the decoded
			// URL, and ConnectRPC procedure paths carry no percent-encoding.
			pr.Out.URL.Path, pr.Out.URL.RawPath = route.path, ""
		},
		// A shard that is down is an expected state here (RefreshRoutes keeps a route
		// for every declared instance), so answer with something the developer can act
		// on instead of letting net/http log over the running TUI.
		ErrorLog: slog.NewLogLogger(slog.DiscardHandler, slog.LevelError),
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, _ error) {
			instance := "shard"
			if route, ok := r.Context().Value(routeKey{}).(*resolvedRoute); ok {
				instance = route.instance
			}

			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			w.Header().Set("X-Content-Type-Options", "nosniff")
			w.WriteHeader(http.StatusBadGateway)
			// #nosec G705 -- instance is a key that already matched the route table, and the
			// response is text/plain with nosniff, so it cannot be interpreted as markup.
			fmt.Fprintf(w, "%s is not reachable; it may be starting or crashed — try `world logs`\n", instance)
		},
	}

	return e
}

// resolvedRoute is what ServeHTTP worked out for one request.
type resolvedRoute struct {
	backend  *url.URL
	path     string
	instance string
}

// RouteKey is "project/instance": the path a client dials, and one of the two prefixes
// the chart's HTTPRoute matches. Segments are used as-is, as the chart uses them.
func RouteKey(project, instance string) string {
	return project + "/" + instance
}

// LegacyRouteKey is "org/project/instance", the other prefix the chart's HTTPRoute
// matches while organization is set, for clients built before the organization left the path.
func LegacyRouteKey(org, project, instance string) string {
	return org + "/" + project + "/" + instance
}

// SetRoutes swaps the table atomically; called after start and after each reload.
// The input map is cloned so subsequent caller mutations cannot race with ServeHTTP.
func (e *Edge) SetRoutes(r map[string]*url.URL) {
	copied := maps.Clone(r)
	if copied == nil {
		copied = map[string]*url.URL{}
	}

	e.routes.Store(&copied)
}

// Routes returns a copy of the current table.
func (e *Edge) Routes() map[string]*url.URL {
	cur := *e.routes.Load()
	out := make(map[string]*url.URL, len(cur))
	maps.Copy(out, cur)

	return out
}

func (e *Edge) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	routes := *e.routes.Load()
	// Two prefixes, the same two the chart's HTTPRoute matches: /<project>/<instance>/... is
	// what clients dial; /<org>/<project>/<instance>/... is kept while the world has an
	// organization, for clients built before it left the path.
	//
	// The longer prefix is tried first, as Gateway API picks the longest matching path.
	// When organization == project, /<org>/<project>/<instance>/... also starts with a
	// valid /<project>/<instance>/ prefix; matching that first would send it to the wrong
	// instance. Trying the legacy key first cannot steal a two-segment request: its third
	// segment is a dotted ConnectRPC service name, and instance IDs are DNS labels.
	seg := strings.SplitN(r.URL.Path, "/", 5) // "", a, b, c, rest
	if len(seg) == 5 {
		if backend, ok := routes[seg[1]+"/"+seg[2]+"/"+seg[3]]; ok {
			e.serve(w, r, backend, "/"+seg[4], seg[3])
			return
		}
	}

	if len(seg) >= 4 {
		if backend, ok := routes[seg[1]+"/"+seg[2]]; ok {
			e.serve(w, r, backend, "/"+strings.Join(seg[3:], "/"), seg[2])
			return
		}
	}

	http.NotFound(w, r)
}

func (e *Edge) serve(w http.ResponseWriter, r *http.Request, backend *url.URL, path, instance string) {
	route := &resolvedRoute{backend: backend, path: path, instance: instance}
	e.proxy.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), routeKey{}, route)))
}

// Serve listens on addr for HTTP/1.1 and h2c until ctx is cancelled.
func (e *Edge) Serve(ctx context.Context, addr string) error {
	ln, err := e.Listen(ctx, addr)
	if err != nil {
		return err
	}

	return e.ServeListener(ctx, ln)
}

// Listen binds addr, so the caller learns synchronously whether the port is its own. A
// bind failure names the port so the user can find the squatter.
func (e *Edge) Listen(ctx context.Context, addr string) (net.Listener, error) {
	ln, err := (&net.ListenConfig{}).Listen(ctx, "tcp", addr)
	if err != nil {
		_, port, _ := net.SplitHostPort(addr)

		return nil, fmt.Errorf(
			"edge cannot listen on %s (something else holds port %s; try `lsof -i :%s`): %w",
			addr,
			port,
			port,
			err,
		)
	}

	return ln, nil
}

// ServeListener serves HTTP/1.1 and h2c on ln until ctx is cancelled.
func (e *Edge) ServeListener(ctx context.Context, ln net.Listener) error {
	if e.transport != nil {
		defer e.transport.CloseIdleConnections()
	}

	p := new(http.Protocols)
	p.SetHTTP1(true)
	p.SetUnencryptedHTTP2(true) // Unity and curl --http2-prior-knowledge send h2c directly
	srv := &http.Server{
		Handler:           e,
		Protocols:         p,
		ReadHeaderTimeout: 10 * time.Second,
		// A stray TLS hello or port scan on 8080 would otherwise log over the running TUI.
		ErrorLog: slog.NewLogLogger(slog.DiscardHandler, slog.LevelError),
	}

	errCh := make(chan error, 1)
	go func() { errCh <- srv.Serve(ln) }()

	select {
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		if err := srv.Shutdown(shutdownCtx); err != nil {
			_ = srv.Close()
		}

		// Wait for srv.Serve(ln) to return so ln is guaranteed closed before
		// ServeListener returns, even when ctx cancels before Serve tracks ln.
		if err := <-errCh; err != nil && !errors.Is(err, http.ErrServerClosed) {
			return err
		}

		return nil
	case err := <-errCh:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}

		return err
	}
}
