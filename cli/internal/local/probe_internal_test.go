package local

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

// A listener that accepts and immediately closes mimics Docker's port proxy in front of a
// container that is not serving yet: a TCP dial succeeds, an HTTP request must not.
func TestShardReadyRejectsAcceptOnlyListener(t *testing.T) {
	ln, port := startDeadListener(t)
	defer ln.Close()

	if shardReady(context.Background(), port) {
		t.Fatal("accept-then-close must not count as ready")
	}
}

func TestShardReadyAcceptsRealServer(t *testing.T) {
	srv, port := startServingListener(t)
	defer srv.Close()

	if !shardReady(context.Background(), port) {
		t.Fatal("a serving shard must count as ready even when it answers 404")
	}
}

func TestProbeRequiresReadyStatus(t *testing.T) {
	t.Parallel()

	for _, test := range []struct {
		code  int
		ready bool
	}{
		{http.StatusOK, true},
		{http.StatusNoContent, true},
		{http.StatusNotFound, true}, // pre-probe shard
		{http.StatusFound, false},
		{http.StatusTooManyRequests, false},
		{http.StatusInternalServerError, false},
		{http.StatusServiceUnavailable, false},
	} {
		t.Run(http.StatusText(test.code), func(t *testing.T) {
			t.Parallel()

			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/readyz" {
					w.WriteHeader(http.StatusOK)
					return
				}

				if test.code == http.StatusFound {
					w.Header().Set("Location", "/")
				}

				w.WriteHeader(test.code)
			}))
			defer srv.Close()

			assert.Equal(t, test.ready, shardReady(t.Context(), srv.Listener.Addr().(*net.TCPAddr).Port))
		})
	}
}

// Each responder needs the other to have started. Serial polling would lose
// one response to a timeout even when both listeners are working.
func TestPoolProbesAreIndependent(t *testing.T) {
	t.Parallel()

	a, b := make(chan struct{}), make(chan struct{})
	listen := func(started, other chan struct{}) int {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			close(started)

			select {
			case <-other:
				w.WriteHeader(http.StatusOK)
			case <-r.Context().Done():
			}
		}))
		t.Cleanup(srv.Close)

		return srv.Listener.Addr().(*net.TCPAddr).Port
	}

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	got := probeInstances(ctx, map[string]int{"a": listen(a, b), "b": listen(b, a)})
	assert.Equal(t, map[string]bool{"a": true, "b": true}, got)
}
