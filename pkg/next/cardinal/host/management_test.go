package host_test

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/pkg/next/cardinal/host"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/transport"
	cardinalv2 "github.com/argus-labs/world-engine/proto/gen/go/worldengine/cardinal/v2"
	"github.com/argus-labs/world-engine/proto/gen/go/worldengine/cardinal/v2/cardinalv2connect"
)

// bearer returns an interceptor that sends the operator's token with every request.
func bearer(token string) connect.Interceptor {
	return connect.UnaryInterceptorFunc(func(next connect.UnaryFunc) connect.UnaryFunc {
		return func(ctx context.Context, req connect.AnyRequest) (connect.AnyResponse, error) {
			req.Header().Set("Authorization", "Bearer "+token)

			return next(ctx, req)
		}
	})
}

// TestDebugServiceIsServedOnTheManagementListener: the debug service is served on the management
// listener, never on the session listener that players reach (review F17). The session listener
// still serves the sessions, and a host without an operator's service, here without
// Options.Debug, binds no management listener.
func TestDebugServiceIsServedOnTheManagementListener(t *testing.T) {
	t.Parallel()

	mods := game(1)
	opts := options(t, t.TempDir(), mods)
	opts.Debug = true

	r := serve(t, opts, mods)
	require.NotNil(t, r.host.ManagementAddr())
	require.NotEqual(t, r.host.Addr().String(), r.host.ManagementAddr().String())

	// On the session listener the debug service is not found.
	httpClient, closeIdle := transport.NewH2CClient()
	defer closeIdle()

	public := cardinalv2connect.NewDebugServiceClient(httpClient, r.url)

	_, err := public.Pause(t.Context(), request(&cardinalv2.PauseRequest{}))
	requireCode(t, connect.CodeUnimplemented, err)

	_, err = public.GetState(t.Context(), request(&cardinalv2.GetStateRequest{}))
	requireCode(t, connect.CodeUnimplemented, err)

	// On the management listener, which is on the loopback interface and has no token, it is
	// served.
	debug, closeDebug := debugClient(r)
	defer closeDebug()

	_, err = debug.Introspect(t.Context(), request(&cardinalv2.IntrospectRequest{}))
	require.NoError(t, err)

	// The sessions are where they were.
	p := newPlayer(t, 0, r.url, r.host.Catalog())
	l, err := p.open(nil)
	require.NoError(t, err)

	t.Cleanup(p.closeIdle)

	require.Eventually(t, func() bool { return l.tick() >= 1 }, 30*time.Second, time.Millisecond)

	// Without Options.Debug there is no management listener.
	off := serve(t, options(t, t.TempDir(), mods), mods)
	assert.Nil(t, off.host.ManagementAddr())
}

// TestManagementListenDefaultsToLoopback: the management listener listens on the loopback
// interface unless it is told otherwise, and an address on the loopback interface needs no token.
func TestManagementListenDefaultsToLoopback(t *testing.T) {
	t.Parallel()

	mods := game(1)
	opts := options(t, t.TempDir(), mods)
	opts.Debug = true
	opts.ManagementListen = ""

	got, err := host.Normalized(opts)
	require.NoError(t, err)
	assert.Equal(t, host.DefaultManagementListen, got.ManagementListen)
	assert.Equal(t, "127.0.0.1:5001", got.ManagementListen)
	assert.Equal(t, host.DefaultDebugStateLimit, got.DebugStateLimit)

	for _, address := range []string{"127.0.0.1:0", "127.0.0.2:5001", "localhost:5001", "[::1]:5001"} {
		opts.ManagementListen = address

		_, err := host.Normalized(opts)
		require.NoError(t, err, address)
	}

	// A name, rather than an address, is served on loopback as well.
	opts.ManagementListen = "localhost:0"
	r := serve(t, opts, mods)

	debug, closeDebug := debugClient(r)
	defer closeDebug()

	_, err = debug.Pause(t.Context(), request(&cardinalv2.PauseRequest{}))
	require.NoError(t, err)
}

// TestManagementListenOffLoopbackNeedsAToken: a shard told to serve its management listener on an
// address other machines may reach, and given no token, does not start. It is refused before it
// takes its journal directory or binds anything.
func TestManagementListenOffLoopbackNeedsAToken(t *testing.T) {
	t.Parallel()

	mods := game(1)
	dir := t.TempDir()

	for _, address := range []string{":0", ":5001", "0.0.0.0:0", "[::]:0", "10.1.2.3:5001", "shard.example:5001"} {
		opts := options(t, dir, mods)
		opts.Debug = true
		opts.ManagementListen = address

		_, err := host.New(opts, mods...)
		require.ErrorContains(t, err, "not a loopback address", address)
		require.ErrorContains(t, err, "CARDINAL_MANAGEMENT_TOKEN", address)

		// With a token it would start: the address is the operator's call.
		opts.ManagementToken = "a-long-random-operator-token"

		_, err = host.Normalized(opts)
		require.NoError(t, err, address)
	}

	opts := options(t, dir, mods)
	opts.Debug = true
	opts.ManagementListen = "no port"

	_, err := host.New(opts, mods...)
	require.ErrorContains(t, err, "not a host:port")

	// Without an operator's service the address is not used, and needs nothing.
	opts.Debug = false
	opts.ManagementListen = "0.0.0.0:0"

	_, err = host.Normalized(opts)
	require.NoError(t, err)

	// Nothing kept the directory: a shard starts on it.
	opts = options(t, dir, mods)
	opts.Debug = true

	h, err := host.New(opts, mods...)
	require.NoError(t, err)
	require.NoError(t, h.Close())
}

// TestManagementTokenIsCheckedOnEveryRequest: with a token, every request to the management
// listener must carry it, before anything of the request is acted on.
func TestManagementTokenIsCheckedOnEveryRequest(t *testing.T) {
	t.Parallel()

	const token = "a-long-random-operator-token"

	mods := game(1)
	opts := options(t, t.TempDir(), mods)
	opts.Debug = true
	opts.ManagementToken = token

	r := serve(t, opts, mods)

	debug, closeDebug := debugClient(r)
	defer closeDebug()

	ctx := t.Context()

	withToken := func(value string) *connect.Request[cardinalv2.PauseRequest] {
		req := request(&cardinalv2.PauseRequest{})
		if value != "" {
			req.Header().Set("Authorization", value)
		}

		return req
	}

	for _, header := range []string{"", "Bearer", "Bearer wrong", "Basic " + token, token, "Bearer " + token + "x"} {
		_, err := debug.Pause(ctx, withToken(header))
		requireCode(t, connect.CodeUnauthenticated, err)
		require.ErrorContains(t, err, "CARDINAL_MANAGEMENT_TOKEN")
	}

	_, err := debug.GetState(ctx, request(&cardinalv2.GetStateRequest{}))
	requireCode(t, connect.CodeUnauthenticated, err)

	_, err = debug.Introspect(ctx, request(&cardinalv2.IntrospectRequest{}))
	requireCode(t, connect.CodeUnauthenticated, err)

	// None of them paused the shard: with the token, Pause is the first.
	_, err = debug.Pause(ctx, withToken("Bearer "+token))
	require.NoError(t, err)

	authorized, closeAuthorized := debugClient(r, connect.WithInterceptors(bearer(token)))
	defer closeAuthorized()

	got, err := authorized.GetState(ctx, request(&cardinalv2.GetStateRequest{OmitJson: true}))
	require.NoError(t, err)
	assert.True(t, got.Msg.GetIsPaused())

	_, err = authorized.Pause(ctx, request(&cardinalv2.PauseRequest{}))
	require.NoError(t, err, "a second Pause is no error")
}

// TestDebugStateIsCapped: a GetState whose state is larger than Options.DebugStateLimit is refused
// with CodeResourceExhausted and says how to ask for less, and the tick loop goes on. A request
// within the limit is served.
func TestDebugStateIsCapped(t *testing.T) {
	t.Parallel()

	mods := game(4)
	opts := options(t, t.TempDir(), mods)
	opts.Debug = true

	r := serve(t, opts, mods)

	debug, closeDebug := debugClient(r)
	defer closeDebug()

	ctx := t.Context()

	whole, err := debug.GetState(ctx, request(&cardinalv2.GetStateRequest{}))
	require.NoError(t, err, "the whole state is within the default limit")

	small := &cardinalv2.GetStateRequest{Types: []string{"combat.DebugFlags"}, OmitEntities: true}

	one, err := debug.GetState(ctx, request(small))
	require.NoError(t, err)
	require.Len(t, one.Msg.GetSingletons(), 1)

	// A limit between the two: the small request is served, the whole state is not.
	limited := options(t, t.TempDir(), mods)
	limited.Debug = true
	limited.DebugStateLimit = 256

	require.Less(t, len(one.Msg.GetSingletons()[0].GetJson())+len(one.Msg.GetSingletons()[0].GetPayload()),
		limited.DebugStateLimit)
	require.Greater(t, len(whole.Msg.GetTables()), 1)

	lr := serve(t, limited, mods)

	capped, closeCapped := debugClient(lr)
	defer closeCapped()

	for _, req := range []*cardinalv2.GetStateRequest{{}, {OmitJson: true}, {OmitJson: true, OmitEntities: true}} {
		_, err = capped.GetState(ctx, request(req))
		requireCode(t, connect.CodeResourceExhausted, err)
		require.ErrorContains(t, err, "CARDINAL_DEBUG_STATE_LIMIT, 256 bytes")
		require.ErrorContains(t, err, "name fewer types")
	}

	before, err := capped.GetState(ctx, request(small))
	require.NoError(t, err)

	// The loop was not held: it goes on ticking.
	require.Eventually(t, func() bool {
		now, err := capped.GetState(ctx, request(small))
		require.NoError(t, err)

		return now.Msg.GetTickHeight() > before.Msg.GetTickHeight()
	}, 30*time.Second, time.Millisecond)
}

// TestAManagementConnectionDoesNotHoldTheShutdown: a request to the management listener that never
// finishes arriving does not take the shutdown's time from the sessions. Its connection is closed
// beside the rest of the shutdown, after a teardown, and the shard stops cleanly well within the
// sessions' drain.
func TestAManagementConnectionDoesNotHoldTheShutdown(t *testing.T) {
	t.Parallel()

	mods := game(1)
	opts := options(t, t.TempDir(), mods)
	opts.Debug = true
	opts.ShutdownTimeout = 9 * time.Second // A drain of 6 s.
	opts.Sessions.TeardownGrace = 100 * time.Millisecond

	r := serve(t, opts, mods)

	conn, err := (&net.Dialer{}).DialContext(t.Context(), "tcp", r.host.ManagementAddr().String())
	require.NoError(t, err)

	defer conn.Close()

	reader := bufio.NewReader(conn)

	// One request answered, so that the server has the connection; then the head of one whose
	// body never comes.
	_, err = fmt.Fprint(conn, "POST "+cardinalv2connect.DebugServiceIntrospectProcedure+" HTTP/1.1\r\n"+
		"Host: shard\r\nContent-Type: application/proto\r\nContent-Length: 0\r\n\r\n")
	require.NoError(t, err)

	resp, err := http.ReadResponse(reader, nil)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	_, err = io.Copy(io.Discard, resp.Body)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())

	_, err = fmt.Fprint(conn, "POST "+cardinalv2connect.DebugServiceGetStateProcedure+" HTTP/1.1\r\n"+
		"Host: shard\r\nContent-Type: application/proto\r\nContent-Length: 100\r\n\r\nab")
	require.NoError(t, err)

	time.Sleep(50 * time.Millisecond) // For the server to read the head: nothing says it has.

	began := time.Now()

	require.NoError(t, r.stop())
	assert.Less(t, time.Since(began), 4*time.Second, "the management connection held the shutdown")
}
