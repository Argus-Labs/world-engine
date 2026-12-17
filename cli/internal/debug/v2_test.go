package debug_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	cardinalv1 "github.com/argus-labs/world-engine/proto/gen/go/worldengine/cardinal/v1"
	"github.com/argus-labs/world-engine/proto/gen/go/worldengine/cardinal/v1/cardinalv1connect"
	worldv2 "github.com/argus-labs/world-engine/proto/gen/go/worldengine/world/v2"
	"github.com/argus-labs/world-engine/templates/basic/server/game"

	"github.com/argus-labs/world-engine/cli/internal/debug"
	"github.com/argus-labs/world-engine/cli/internal/shardclient"
	"github.com/argus-labs/world-engine/cli/internal/shardtest"
)

func TestParseProtocol(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct {
		input string
		want  debug.Protocol
	}{
		{"", debug.ProtocolAuto},
		{"auto", debug.ProtocolAuto},
		{" V2 ", debug.ProtocolV2},
		{"v1", debug.ProtocolV1},
	} {
		got, err := debug.ParseProtocol(tt.input)
		require.NoError(t, err, tt.input)
		assert.Equal(t, tt.want, got, tt.input)
	}

	_, err := debug.ParseProtocol("v3")
	require.ErrorContains(t, err, `protocol must be one of auto, v1, v2; got "v3"`)
}

// nicknames returns the nicknames of the players a v2 shard holds, in table order.
func nicknames(t *testing.T, shard *shardtest.Shard) []string {
	t.Helper()

	res, err := shard.Management().Debug().GetState(t.Context(), connect.NewRequest(&worldv2.GetStateRequest{
		Types: []string{"game.PlayerTag"}, OmitEntities: true,
	}))
	require.NoError(t, err)
	require.Len(t, res.Msg.GetTables(), 1)

	var names []string

	for _, row := range res.Msg.GetTables()[0].GetRows() {
		var tag struct {
			Nickname string `json:"Nickname"`
		}
		require.NoError(t, json.Unmarshal([]byte(row.GetJson()), &tag))

		names = append(names, tag.Nickname)
	}

	return names
}

// TestActionsOnAV2Shard: the debugger's actions, written against the first Cardinal's debug
// service, drive a shard on the new runtime that the client found by asking it: pause, step by
// one tick and by many, resume, and the pause a step of a running shard makes first.
func TestActionsOnAV2Shard(t *testing.T) {
	t.Parallel()

	shard := shardtest.Start(t, shardtest.Options{})
	ctx := t.Context()

	for _, protocol := range []debug.Protocol{debug.ProtocolAuto, debug.ProtocolV2} {
		client := debug.Dial(shard.Management(), protocol)

		msg, err := debug.Pause(ctx, client, "game")
		require.NoError(t, err)

		at, paused := shard.Tick()
		require.True(t, paused)
		assert.Equal(t, fmt.Sprintf(`Paused instance "game" at tick %d`, at), msg.Message)

		// A paused shard stays where it is.
		still, _ := shard.Tick()
		assert.Equal(t, at, still)

		msg, err = debug.StepTicks(25)(ctx, client, "game")
		require.NoError(t, err)
		assert.Equal(t, fmt.Sprintf(`Stepped instance "game" 25 ticks to tick %d`, at+25), msg.Message)

		msg, err = debug.Step(ctx, client, "game")
		require.NoError(t, err)
		assert.Equal(t, fmt.Sprintf(`Stepped instance "game" to tick %d`, at+26), msg.Message)

		stepped, paused := shard.Tick()
		assert.Equal(t, at+26, stepped)
		assert.True(t, paused, "a step leaves the shard paused")

		msg, err = debug.Resume(ctx, client, "game")
		require.NoError(t, err)
		assert.Equal(t, `Resumed instance "game"`, msg.Message)

		_, paused = shard.Tick()
		assert.False(t, paused)
		shard.WaitForTick(at + 30)

		// A step of a running shard pauses it first, as on the first Cardinal.
		msg, err = debug.Step(ctx, client, "game")
		require.NoError(t, err)
		assert.Contains(t, msg.Message, `Paused and stepped instance "game" to tick `)

		_, err = debug.Resume(ctx, client, "game")
		require.NoError(t, err)

		msg, err = debug.StepTicks(3)(ctx, client, "game")
		require.NoError(t, err)
		assert.Contains(t, msg.Message, `Paused and stepped instance "game" 3 ticks to tick `)

		_, paused = shard.Tick()
		assert.True(t, paused)

		_, err = debug.Resume(ctx, client, "game")
		require.NoError(t, err)
	}
}

// TestResetOnAV2Shard: a reset leaves the shard paused on the state its Init systems build, as
// it does on the first Cardinal: what a command had added is gone.
func TestResetOnAV2Shard(t *testing.T) {
	t.Parallel()

	shard := shardtest.Start(t, shardtest.Options{Resettable: true})
	client := debug.Dial(shard.Management(), debug.ProtocolAuto)

	v2 := shard.Client()

	desc, err := v2.Describe(t.Context())
	require.NoError(t, err)

	_, reply, err := v2.SendCommand(t.Context(), desc, "tester", "CreatePlayer", []byte(`{"Nickname": "ada"}`),
		shardclient.AsPlayer("tester"))
	require.NoError(t, err)
	require.True(t, reply.OK(), "%+v", reply)
	require.Contains(t, nicknames(t, shard), "ada")

	msg, err := debug.Reset(t.Context(), client, "game")
	require.NoError(t, err)
	assert.Equal(t, `Paused and reset instance "game"`, msg.Message)

	_, paused := shard.Tick()
	assert.True(t, paused)

	want := make([]string, game.DefaultPlayers)
	for i := range want {
		want[i] = game.DefaultPlayerName(i)
	}

	assert.Equal(t, want, nicknames(t, shard))

	// Paused already: reset again, with no pause to make first.
	msg, err = debug.Reset(t.Context(), client, "game")
	require.NoError(t, err)
	assert.Equal(t, `Reset instance "game"`, msg.Message)
	assert.Equal(t, want, nicknames(t, shard))
}

// TestResetNeedsTheDebugModule: a game without the host's debug module cannot be reset, and the
// error says what is missing.
func TestResetNeedsTheDebugModule(t *testing.T) {
	t.Parallel()

	shard := shardtest.Start(t, shardtest.Options{})

	_, err := debug.Reset(t.Context(), debug.Dial(shard.Management(), debug.ProtocolAuto), "game")
	require.ErrorContains(t, err, "server.DebugModule()")
	assert.Equal(t, connect.CodeUnimplemented, connect.CodeOf(err))
}

// firstCardinal is a debug service of the first Cardinal.
type firstCardinal struct {
	cardinalv1connect.UnimplementedDebugServiceHandler

	pauses, steps atomic.Int32
}

func (f *firstCardinal) Pause(
	context.Context, *connect.Request[cardinalv1.PauseRequest],
) (*connect.Response[cardinalv1.PauseResponse], error) {
	f.pauses.Add(1)

	return connect.NewResponse(&cardinalv1.PauseResponse{TickHeight: 7}), nil
}

func (f *firstCardinal) Step(
	context.Context, *connect.Request[cardinalv1.StepRequest],
) (*connect.Response[cardinalv1.StepResponse], error) {
	return connect.NewResponse(
		&cardinalv1.StepResponse{TickHeight: 7 + uint64(f.steps.Add(1))},
	), nil
}

// TestDialFallsBackToTheFirstCardinal: a shard that does not describe itself as a v2 shard is
// spoken to as before, after one question and not one per request.
func TestDialFallsBackToTheFirstCardinal(t *testing.T) {
	t.Parallel()

	service := &firstCardinal{}

	var asked atomic.Int32

	mux := http.NewServeMux()
	mux.Handle(cardinalv1connect.NewDebugServiceHandler(service))
	mux.HandleFunc("/worldengine.world.v2.DebugService/", func(w http.ResponseWriter, r *http.Request) {
		asked.Add(1)
		http.NotFound(w, r)
	})

	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)

	client := debug.Dial(shardclient.Management{URL: server.URL}, debug.ProtocolAuto)

	assert.Zero(t, asked.Load(), "nothing is sent before the client is used")

	msg, err := debug.Pause(t.Context(), client, "game")
	require.NoError(t, err)
	assert.Equal(t, `Paused instance "game" at tick 7`, msg.Message)

	// Many ticks on a service that steps one at a time.
	msg, err = debug.StepTicks(3)(t.Context(), client, "game")
	require.NoError(t, err)
	assert.Equal(t, `Stepped instance "game" 3 ticks to tick 10`, msg.Message)

	assert.Equal(t, int32(1), service.pauses.Load())
	assert.Equal(t, int32(3), service.steps.Load())
	assert.Equal(t, int32(1), asked.Load(), "the shard is asked once")

	// Forced either way, nothing is asked.
	_, err = debug.Pause(t.Context(), debug.Dial(shardclient.Management{URL: server.URL}, debug.ProtocolV1), "game")
	require.NoError(t, err)
	assert.Equal(t, int32(1), asked.Load())

	_, err = debug.Pause(t.Context(), debug.Dial(shardclient.Management{URL: server.URL}, debug.ProtocolV2), "game")
	require.Error(t, err)
	assert.True(t, shardclient.NotServed(err), "%v", err)
}

// TestForcedV1OnAV2Shard: the flag decides, even wrongly.
func TestForcedV1OnAV2Shard(t *testing.T) {
	t.Parallel()

	shard := shardtest.Start(t, shardtest.Options{})

	_, err := debug.Pause(t.Context(), debug.Dial(shard.Management(), debug.ProtocolV1), "game")
	require.Error(t, err)

	_, paused := shard.Tick()
	assert.False(t, paused)
}

// TestDialOfWhatServesNeitherService: the error says what the likeliest cause is.
func TestDialOfWhatServesNeitherService(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.NotFoundHandler())
	t.Cleanup(server.Close)

	_, err := debug.Pause(t.Context(), debug.Dial(shardclient.Management{URL: server.URL}, debug.ProtocolAuto), "game")
	require.ErrorContains(t, err, "serves no debug service")
	require.ErrorContains(t, err, "WORLD_DEBUG=true")
	require.ErrorContains(t, err, "management listener")

	// An address that does not answer is reported as the first Cardinal's client reports it.
	server.Close()

	_, err = debug.Pause(t.Context(), debug.Dial(shardclient.Management{URL: server.URL}, debug.ProtocolAuto), "game")
	require.Error(t, err)
	assert.NotContains(t, err.Error(), "serves no debug service")
}

// TestDebugIsReachedOnTheManagementListener: the debugger drives a shard through its management
// listener. The address players reach serves no debug service, and the error of a client
// pointed at it says where the service is; the shard keeps running.
func TestDebugIsReachedOnTheManagementListener(t *testing.T) {
	t.Parallel()

	shard := shardtest.Start(t, shardtest.Options{})
	require.NotEqual(t, shard.URL, shard.ManagementURL)

	_, err := debug.Pause(t.Context(), debug.Dial(shardclient.Management{URL: shard.URL}, debug.ProtocolAuto), "game")
	require.ErrorContains(t, err, "serves no debug service")
	require.ErrorContains(t, err, "management listener")
	require.ErrorContains(t, err, "management_address")

	_, paused := shard.Tick()
	assert.False(t, paused)

	_, err = debug.Pause(t.Context(), debug.Dial(shardclient.Management{URL: shard.URL}, debug.ProtocolV2), "game")
	require.Error(t, err)
	assert.True(t, shardclient.NotServed(err), "%v", err)

	msg, err := debug.Pause(t.Context(), debug.Dial(shard.Management(), debug.ProtocolAuto), "game")
	require.NoError(t, err)
	assert.Contains(t, msg.Message, `Paused instance "game"`)

	_, paused = shard.Tick()
	assert.True(t, paused)
}

// TestDebugNeedsTheManagementToken: a shard started with a management token refuses the debugger
// without it, whichever protocol the debugger was told, with an error that names the setting that
// gives the CLI the token; auto does not take the refusal for a first Cardinal. With the token
// the debugger drives the shard.
func TestDebugNeedsTheManagementToken(t *testing.T) {
	t.Parallel()

	shard := shardtest.Start(t, shardtest.Options{ManagementToken: "s3cret"})
	without := shardclient.Management{URL: shard.ManagementURL}

	for _, protocol := range []debug.Protocol{debug.ProtocolAuto, debug.ProtocolV2} {
		_, err := debug.Pause(t.Context(), debug.Dial(without, protocol), "game")
		require.Error(t, err, protocol)
		assert.Equal(t, connect.CodeUnauthenticated, connect.CodeOf(err), protocol)
		require.ErrorContains(t, err, "needs the operator's token", protocol)
		require.ErrorContains(t, err, shardclient.TokenEnv, protocol)
		assert.NotContains(t, err.Error(), "serves no debug service", protocol)
	}

	_, paused := shard.Tick()
	assert.False(t, paused)

	_, err := debug.Pause(t.Context(), debug.Dial(shardclient.Management{URL: shard.ManagementURL, Token: "guess"},
		debug.ProtocolAuto), "game")
	require.ErrorContains(t, err, "refused the token it was sent")

	msg, err := debug.StepTicks(4)(t.Context(), debug.Dial(shard.Management(), debug.ProtocolAuto), "game")
	require.NoError(t, err)
	assert.Contains(t, msg.Message, `Paused and stepped instance "game" 4 ticks`)

	_, paused = shard.Tick()
	assert.True(t, paused)
}

// TestAutoClientDoesNotCacheTransientProbeFailure verifies that a canceled or transient
// probe failure does not lock an auto-detected v2 shard onto v1 forever.
func TestAutoClientDoesNotCacheTransientProbeFailure(t *testing.T) {
	t.Parallel()

	shard := shardtest.Start(t, shardtest.Options{})
	client := debug.Dial(shard.Management(), debug.ProtocolAuto)

	canceled, cancel := context.WithCancel(t.Context())
	cancel()

	_, err := debug.Pause(canceled, client, "game")
	require.Error(t, err)

	// A follow-up call with a live context must re-probe and drive the shard as v2.
	msg, err := debug.Pause(t.Context(), client, "game")
	require.NoError(t, err)
	assert.Contains(t, msg.Message, `Paused instance "game"`)

	_, paused := shard.Tick()
	assert.True(t, paused)
}

// TestAutoClientConcurrentCallerCancelsWhileProbeStalled verifies that autoClient
// does not hold its mutex across the network Introspect probe, so a second caller
// honors its own context cancellation promptly while the first caller's probe is stalled.
func TestAutoClientConcurrentCallerCancelsWhileProbeStalled(t *testing.T) {
	t.Parallel()

	probeStarted := make(chan struct{})
	releaseProbe := make(chan struct{})

	var once sync.Once

	mux := http.NewServeMux()
	mux.HandleFunc("/worldengine.world.v2.DebugService/Introspect", func(w http.ResponseWriter, r *http.Request) {
		once.Do(func() { close(probeStarted) })

		select {
		case <-releaseProbe:
			http.NotFound(w, r)
		case <-r.Context().Done():
		}
	})
	mux.HandleFunc("/", http.NotFound)

	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)

	client := debug.Dial(shardclient.Management{URL: server.URL}, debug.ProtocolAuto)

	ctx1, cancel1 := context.WithCancel(t.Context())
	defer cancel1()

	done1 := make(chan error, 1)

	go func() {
		_, err := debug.Pause(ctx1, client, "game")
		done1 <- err
	}()

	// Wait until caller 1 is actively stalled inside the Introspect RPC.
	<-probeStarted

	ctx2, cancel2 := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel2()

	start := time.Now()
	_, err2 := debug.Pause(ctx2, client, "game")
	elapsed := time.Since(start)

	require.Error(t, err2)
	require.ErrorIs(t, err2, context.DeadlineExceeded)
	assert.Less(t, elapsed, time.Second, "second caller must not wait behind stalled probe")

	// Unblock caller 1 and verify clean completion.
	close(releaseProbe)
	cancel1()

	select {
	case <-done1:
	case <-time.After(2 * time.Second):
		t.Fatal("first caller did not finish after probe unblocked")
	}
}
