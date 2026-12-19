package server_test

import (
	"context"
	"io"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	worldv3 "github.com/argus-labs/world-engine/proto/gen/go/worldengine/world/v3"
	"github.com/argus-labs/world-engine/world"
	"github.com/argus-labs/world-engine/world/server"
)

// Probe over the player listener. A request must never queue behind a simulation
// or link that is stuck, including while a shard is starting or draining.
func probe(t *testing.T, r *running, path string) int {
	t.Helper()

	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, r.url+path, nil)
	require.NoError(t, err)
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)

	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	assert.Empty(t, body)
	assert.Equal(t, "no-store", resp.Header.Get("Cache-Control"))

	return resp.StatusCode
}

func TestProbeFollowsTickLoop(t *testing.T) {
	t.Parallel()

	firstTick, unblockTick := make(chan struct{}), make(chan struct{})
	closing, unblockClose := make(chan struct{}), make(chan struct{})

	var first sync.Once

	link := &recordingLink{
		onCommitted: func(*world.World, *world.TickResult) {
			first.Do(func() {
				close(firstTick)
				<-unblockTick
			})
		},
		onClose: func(*world.World) {
			close(closing)
			<-unblockClose
		},
	}

	factory := game(1)
	opts := options(t, t.TempDir(), factory)
	opts.Debug = true
	opts.Links = []server.Link{link}
	r := serve(t, opts, factory)

	resumeTick := sync.OnceFunc(func() { close(unblockTick) })
	defer resumeTick()
	defer close(unblockClose)

	select {
	case <-firstTick:
	case <-time.After(5 * time.Second):
		t.Fatal("the first tick never reached the link")
	}

	require.Equal(t, http.StatusOK, probe(t, r, "/livez"))
	require.Equal(t, http.StatusServiceUnavailable, probe(t, r, "/readyz"))
	resumeTick()

	waitReady := func() {
		t.Helper()
		require.True(t, await(func() bool { return probe(t, r, "/readyz") == http.StatusOK }, 5*time.Second))
	}
	waitReady()

	debug, closeDebug := debugClient(r)
	defer closeDebug()

	_, err := debug.Pause(t.Context(), request(&worldv3.PauseRequest{}))
	require.NoError(t, err)
	assert.Equal(t, http.StatusOK, probe(t, r, "/livez"))
	assert.Equal(t, http.StatusServiceUnavailable, probe(t, r, "/readyz"))
	_, err = debug.Resume(t.Context(), request(&worldv3.ResumeRequest{}))
	require.NoError(t, err)
	waitReady()

	r.cancel()

	select {
	case <-closing:
	case <-time.After(5 * time.Second):
		t.Fatal("shutdown never reached the link")
	}

	assert.Equal(t, http.StatusServiceUnavailable, probe(t, r, "/readyz"))
}

func TestClosedServerCannotBeServed(t *testing.T) {
	t.Parallel()

	factory := game(1)
	h := boot(t, options(t, t.TempDir(), factory), factory).host
	require.NoError(t, h.Close())
	require.NoError(t, h.Close())
	require.ErrorContains(t, h.Serve(t.Context()), "closed")
}

func TestServeAndCloseHaveOneOwner(t *testing.T) {
	t.Parallel()

	factory := game(1)

	opts := options(t, t.TempDir(), factory)
	for range 8 {
		h := boot(t, opts, factory).host
		ctx, cancel := context.WithCancel(t.Context())

		done := make(chan error, 1)
		go func() { done <- h.Serve(ctx) }()

		closeErr := h.Close()

		cancel()

		serveErr := <-done
		if closeErr == nil {
			require.ErrorContains(t, serveErr, "closed")
		} else {
			require.NoError(t, serveErr)
			require.ErrorContains(t, closeErr, "served")
		}
	}
}
