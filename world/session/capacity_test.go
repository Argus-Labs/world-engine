package session_test

import (
	"context"
	"net/http"
	"strconv"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	worldv3 "github.com/argus-labs/world-engine/proto/gen/go/worldengine/world/v3"
	"github.com/argus-labs/world-engine/proto/gen/go/worldengine/world/v3/worldv3connect"
	"github.com/argus-labs/world-engine/world/session"
)

func TestSessionCapacity(t *testing.T) {
	t.Parallel()

	h := newHarness(t, func(o *session.Options) { o.MaxSessions = 1 })
	first := h.open("alice", h.fresh()).join()
	token := first.token()

	requireCode(t, connect.CodeResourceExhausted, h.openError("bob", h.fresh()))

	// The server-streaming browser transport shares the same registry.
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	c := worldv3connect.NewSessionServiceClient(http.DefaultClient, h.http.URL)
	req := connect.NewRequest(&worldv3.SubscribeRequest{Hello: h.fresh().hello})
	req.Header().Set(session.DevPlayerIDHeader, "carol")

	sub, err := c.Subscribe(ctx, req)
	if err == nil {
		require.False(t, sub.Receive())
		err = sub.Err()
	}

	requireCode(t, connect.CodeResourceExhausted, err)
	require.Equal(t, uint64(2), h.srv.Stats().AtCapacity)
	assert.Zero(t, h.srv.Stats().Refused)
	assert.Equal(t, uint64(1), h.srv.Stats().Opened)

	again := h.open("alice", first.again()).join()
	requireCode(t, connect.CodeAborted, first.ended())
	assert.Equal(t, token, again.token())
	assert.Equal(t, 1, h.srv.Sessions())

	again.cancel()
	require.Eventually(t, func() bool { return h.srv.Sessions() == 0 }, 5*time.Second, time.Millisecond)

	bob := h.open("bob", h.fresh()).join()
	assert.NotEmpty(t, bob.token())
	require.Equal(t, uint64(3), h.srv.Stats().Opened)
}

func TestConcurrentSessionCapacity(t *testing.T) {
	t.Parallel()

	const limit, arrivals = 4, 24

	h := newHarness(t, func(o *session.Options) { o.MaxSessions = limit })

	type attempt struct {
		client *client
		err    error
	}

	done := make(chan attempt, arrivals)
	start := make(chan struct{})

	var wg sync.WaitGroup
	for i := range arrivals {
		wg.Go(func() {
			<-start

			c, err := h.tryOpen(strconv.Itoa(i), h.fresh())
			done <- attempt{c, err}
		})
	}

	close(start)
	wg.Wait()
	close(done)

	// Clients hold their slot until test cleanup. Every other stream should
	// get a capacity error without replacing an admitted identity.
	require.Eventually(t, func() bool {
		stats := h.srv.Stats()
		return stats.Opened+stats.AtCapacity == arrivals
	}, 10*time.Second, time.Millisecond)
	assert.Equal(t, limit, h.srv.Sessions())
	assert.Equal(t, uint64(arrivals-limit), h.srv.Stats().AtCapacity)

	for result := range done {
		if result.err != nil {
			requireCode(t, connect.CodeResourceExhausted, result.err)
			continue
		}

		c := result.client

		require.Eventually(t, func() bool {
			h.poll()
			return c.ready() || !c.open()
		}, 5*time.Second, time.Millisecond)

		if !c.ready() {
			requireCode(t, connect.CodeResourceExhausted, c.ended())
		}
	}
}
