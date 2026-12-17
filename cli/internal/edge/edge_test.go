package edge_test

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/argus-labs/world-engine/cli/internal/edge"
)

// h2cBackend mimics a shard: h2c-only, echoes the host and path it saw and streams two
// chunks, holding the second until release is closed (nil: write both at once).
func h2cBackend(t *testing.T, release <-chan struct{}) *url.URL {
	t.Helper()

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	p := new(http.Protocols)
	p.SetUnencryptedHTTP2(true)

	srv := &http.Server{
		Protocols:         p,
		ReadHeaderTimeout: time.Second,
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("X-Proto", r.Proto)
			w.Header().Set("X-Host", r.Host) // the edge dials this backend's own address
			w.Header().Set("X-Path", r.URL.Path)
			w.WriteHeader(http.StatusOK)
			fmt.Fprint(w, "one;")

			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}

			if release != nil {
				<-release
			}

			fmt.Fprint(w, "two")
		}),
	}
	go func() { _ = srv.Serve(ln) }()

	t.Cleanup(func() { _ = srv.Close() })

	return &url.URL{Scheme: "http", Host: ln.Addr().String()}
}

func newEdge(t *testing.T, release <-chan struct{}) (*edge.Edge, *httptest.Server) {
	t.Helper()

	e := edge.New()
	e.SetRoutes(map[string]*url.URL{edge.RouteKey("my-game", "gameplay-2"): h2cBackend(t, release)})
	srv := httptest.NewUnstartedServer(e)
	p := new(http.Protocols)
	p.SetHTTP1(true)
	p.SetUnencryptedHTTP2(true)
	srv.Config.Protocols = p
	srv.Start()
	t.Cleanup(srv.Close)

	return e, srv
}

func TestEdgeStripsPrefixAndSpeaksH2CToShard(t *testing.T) {
	_, srv := newEdge(t, nil)

	resp, err := http.Get(srv.URL + "/my-game/gameplay-2/worldengine.cardinal.v1.CardinalService/Query")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK || string(body) != "one;two" {
		t.Fatalf("status=%d body=%q", resp.StatusCode, body)
	}

	if got := resp.Header.Get("X-Path"); got != "/worldengine.cardinal.v1.CardinalService/Query" {
		t.Fatalf("backend saw path %q", got)
	}

	if got := resp.Header.Get("X-Proto"); got != "HTTP/2.0" {
		t.Fatalf("backend saw %s, want h2c", got)
	}
}

func TestEdgeAcceptsH2CFromClient(t *testing.T) {
	_, srv := newEdge(t, nil)
	tr := &http.Transport{Protocols: new(http.Protocols)}
	tr.Protocols.SetUnencryptedHTTP2(true)
	client := &http.Client{Transport: tr}

	resp, err := client.Get(srv.URL + "/my-game/gameplay-2/x")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	if resp.Proto != "HTTP/2.0" || resp.StatusCode != http.StatusOK {
		t.Fatalf("proto=%s status=%d", resp.Proto, resp.StatusCode)
	}
}

func TestEdgeUnknownRouteIs404(t *testing.T) {
	_, srv := newEdge(t, nil)
	for _, path := range []string{"/nope", "/my-game/gameplay-2", "/my-game/lobby/x", "/"} {
		resp, err := http.Get(srv.URL + path)
		if err != nil {
			t.Fatal(err)
		}

		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusNotFound {
			t.Fatalf("%s: status=%d, want 404", path, resp.StatusCode)
		}
	}
}

// With organization == project, a legacy /<org>/<project>/<instance>/ path also starts
// with a valid /<project>/<instance>/ prefix. The edge must take the longer match, as
// Gateway API does, and still route plain two-segment paths that no legacy key claims.
func TestEdgePrefersLongestPrefix(t *testing.T) {
	const (
		org     = "demo"
		project = "demo"
		rpc     = "/worldengine.cardinal.v1.CardinalService/SendCommand"
	)

	backends := map[string]*url.URL{"demo": h2cBackend(t, nil), "main": h2cBackend(t, nil)}
	routes := map[string]*url.URL{}

	for instance, u := range backends {
		routes[edge.RouteKey(project, instance)] = u
		routes[edge.LegacyRouteKey(org, project, instance)] = u
	}
	// A second organization's legacy key, whose path collides with no two-segment key.
	routes[edge.LegacyRouteKey("argus", project, "main")] = routes[edge.RouteKey(project, "main")]

	e := edge.New()
	e.SetRoutes(routes)

	srv := httptest.NewServer(e)
	t.Cleanup(srv.Close)

	tests := []struct {
		name    string
		path    string
		backend string // empty: 404
	}{
		{name: "legacy path whose head is another instance's key", path: "/demo/demo/main" + rpc, backend: "main"},
		{name: "legacy path whose head is the same instance's key", path: "/demo/demo/demo" + rpc, backend: "demo"},
		{name: "legacy path", path: "/argus/demo/main" + rpc, backend: "main"},
		{name: "two-segment path", path: "/demo/main" + rpc, backend: "main"},
		{name: "two-segment path that is a legacy key prefix", path: "/demo/demo" + rpc, backend: "demo"},
		{name: "no match", path: "/demo/lobby" + rpc},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resp, err := http.Get(srv.URL + tt.path)
			if err != nil {
				t.Fatal(err)
			}

			_ = resp.Body.Close()

			if tt.backend == "" {
				if resp.StatusCode != http.StatusNotFound {
					t.Fatalf("status = %d, want 404", resp.StatusCode)
				}

				return
			}

			if resp.StatusCode != http.StatusOK {
				t.Fatalf("status = %d, want 200", resp.StatusCode)
			}

			backend := resp.Header.Get("X-Host")
			for name, u := range backends {
				if u.Host == backend {
					backend = name
				}
			}

			if path := resp.Header.Get("X-Path"); backend != tt.backend || path != rpc {
				t.Fatalf("reached backend %q with path %q, want %q with %q", backend, path, tt.backend, rpc)
			}
		})
	}
}

func TestEdgeStreamsFlushes(t *testing.T) {
	release := make(chan struct{})
	_, srv := newEdge(t, release)

	resp, err := http.Get(srv.URL + "/my-game/gameplay-2/stream")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	buf := make([]byte, len("one;"))

	n, err := io.ReadFull(resp.Body, buf) // must return before the backend writes "two"
	if err != nil || string(buf[:n]) != "one;" {
		t.Fatalf("first read = %q, %v; want the first flushed chunk alone", buf[:n], err)
	}

	close(release)

	rest, _ := io.ReadAll(resp.Body)
	if string(rest) != "two" {
		t.Fatalf("rest = %q", rest)
	}
}

func TestEdgeRoutesSwapAtomically(t *testing.T) {
	e, srv := newEdge(t, nil)
	e.SetRoutes(nil)

	resp, err := http.Get(srv.URL + "/my-game/gameplay-2/x")
	if err != nil {
		t.Fatal(err)
	}

	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("status=%d after clearing routes", resp.StatusCode)
	}
}

func TestEdgeSetRoutesClonesCallerMap(t *testing.T) {
	e := edge.New()
	key := edge.RouteKey("my-game", "gameplay-2")
	routes := map[string]*url.URL{key: h2cBackend(t, nil)}
	e.SetRoutes(routes)

	// Mutating the caller's map after SetRoutes must not alter the edge's table.
	delete(routes, key)

	srv := httptest.NewServer(e)
	t.Cleanup(srv.Close)

	resp, err := http.Get(srv.URL + "/my-game/gameplay-2/x")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status=%d, want 200 after caller mutated its map", resp.StatusCode)
	}
}

// A declared instance whose container is down keeps its route, so the edge must
// answer with something the developer can act on rather than a bare 502.
func TestEdgeDownShardGetsActionable502(t *testing.T) {
	e := edge.New()

	dead, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	addr := dead.Addr().String()
	_ = dead.Close() // nothing is listening there now

	e.SetRoutes(map[string]*url.URL{
		edge.RouteKey("demo", "gameplay-2"): {Scheme: "http", Host: addr},
	})

	srv := httptest.NewServer(e)
	defer srv.Close()

	resp, err := http.Get(srv.URL + "/demo/gameplay-2/x")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502", resp.StatusCode)
	}

	if !strings.Contains(string(body), "gameplay-2") || !strings.Contains(string(body), "world logs") {
		t.Fatalf("body = %q, want the instance name and what to run", body)
	}
}

func TestServeReportsBusyPort(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	err = edge.New().Serve(t.Context(), ln.Addr().String())
	if err == nil || !strings.Contains(err.Error(), "lsof -i :") {
		t.Fatalf("err = %v, want a busy-port hint", err)
	}
}

func TestServeStopsOnContext(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	e := edge.New()

	ln, err := e.Listen(ctx, "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	done := make(chan error, 1)
	go func() { done <- e.ServeListener(ctx, ln) }()

	// Issue one request against the bound listener so ServeListener is provably
	// accepting traffic before we cancel, with no polling sleep or port-rebind race.
	resp, err := http.Get("http://" + ln.Addr().String() + "/nope")
	if err != nil {
		t.Fatal(err)
	}

	_ = resp.Body.Close()

	cancel()

	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("ServeListener did not return after cancel")
	}
}

// TestServeListenerClosesIdleBackendConnections verifies that ServeListener
// calls CloseIdleConnections on its backend transport when exiting so idle h2c
// connections to shards are torn down promptly instead of lingering.
func TestServeListenerClosesIdleBackendConnections(t *testing.T) {
	backendLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	var (
		newOnce    sync.Once
		closedOnce sync.Once
	)

	connNew := make(chan struct{})
	connClosed := make(chan struct{})

	p := new(http.Protocols)
	p.SetUnencryptedHTTP2(true)

	backendSrv := &http.Server{
		Protocols:         p,
		ReadHeaderTimeout: time.Second,
		ConnState: func(_ net.Conn, state http.ConnState) {
			switch state {
			case http.StateNew:
				newOnce.Do(func() { close(connNew) })
			case http.StateClosed:
				closedOnce.Do(func() { close(connClosed) })
			case http.StateActive, http.StateIdle, http.StateHijacked:
			}
		},
		Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusOK)
			fmt.Fprint(w, "ok")
		}),
	}

	go func() { _ = backendSrv.Serve(backendLn) }()

	t.Cleanup(func() { _ = backendSrv.Close() })

	e := edge.New()
	e.SetRoutes(map[string]*url.URL{
		edge.RouteKey("demo", "game"): {Scheme: "http", Host: backendLn.Addr().String()},
	})

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	edgeLn, err := e.Listen(ctx, "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	serveDone := make(chan error, 1)
	go func() { serveDone <- e.ServeListener(ctx, edgeLn) }()

	resp, err := http.Get("http://" + edgeLn.Addr().String() + "/demo/game/ping")
	if err != nil {
		t.Fatal(err)
	}

	_, _ = io.ReadAll(resp.Body)
	_ = resp.Body.Close()

	<-connNew

	// While ServeListener is running, the backend h2c connection remains pooled/open.
	select {
	case <-connClosed:
		t.Fatal("backend connection closed unexpectedly before ServeListener exited")
	default:
	}

	cancel()

	select {
	case err := <-serveDone:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("ServeListener did not return after cancel")
	}

	// Exiting ServeListener must close idle backend connections promptly.
	select {
	case <-connClosed:
	case <-time.After(2 * time.Second):
		t.Fatal("idle backend connection stayed open after ServeListener returned")
	}
}
