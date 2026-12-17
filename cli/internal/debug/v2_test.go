package debug_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	worldv2 "github.com/argus-labs/world-engine/proto/gen/go/worldengine/world/v2"
	"github.com/argus-labs/world-engine/templates/basic/server/game"

	"github.com/argus-labs/world-engine/cli/internal/debug"
	"github.com/argus-labs/world-engine/cli/internal/shardclient"
	"github.com/argus-labs/world-engine/cli/internal/shardtest"
)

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

// TestActionsOnAV2Shard verifies that the debugger's actions drive a World shard: pause, step by
// one tick and by many, resume, and auto-pausing before stepping a running shard.
func TestActionsOnAV2Shard(t *testing.T) {
	t.Parallel()

	shard := shardtest.Start(t, shardtest.Options{})
	ctx := t.Context()
	client := shard.Management().Debug()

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

	// A step of a running shard pauses it first.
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

// TestResetOnAV2Shard verifies that a reset leaves the shard paused on the state its Init systems
// build: what a command had added is gone.
func TestResetOnAV2Shard(t *testing.T) {
	t.Parallel()

	shard := shardtest.Start(t, shardtest.Options{Resettable: true})
	client := shard.Management().Debug()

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

// TestResetNeedsTheDebugModule verifies that a game without the host's debug module cannot be
// reset, and the error says what is missing.
func TestResetNeedsTheDebugModule(t *testing.T) {
	t.Parallel()

	shard := shardtest.Start(t, shardtest.Options{})

	_, err := debug.Reset(t.Context(), shard.Management().Debug(), "game")
	require.ErrorContains(t, err, "server.DebugModule()")
	assert.Equal(t, connect.CodeUnimplemented, connect.CodeOf(err))
}

// TestDialOfWhatServesNeitherService verifies that an endpoint serving no debug service returns
// actionable error guidance, while an unreachable address returns its dial error directly.
func TestDialOfWhatServesNeitherService(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.NotFoundHandler())
	t.Cleanup(server.Close)

	_, err := debug.Pause(t.Context(), shardclient.Management{URL: server.URL}.Debug(), "game")
	require.ErrorContains(t, err, "serves no debug service")
	require.ErrorContains(t, err, "WORLD_DEBUG=true")
	require.ErrorContains(t, err, "management listener")
	assert.True(t, shardclient.NotServed(err), "%v", err)

	// An address that does not answer reports the dial failure without blaming WORLD_DEBUG.
	server.Close()

	_, err = debug.Pause(t.Context(), shardclient.Management{URL: server.URL}.Debug(), "game")
	require.Error(t, err)
	assert.NotContains(t, err.Error(), "serves no debug service")
}

// TestDebugIsReachedOnTheManagementListener verifies that the debugger drives a shard through its
// management listener, and pointing it at the player address explains where the service is while
// leaving the shard running.
func TestDebugIsReachedOnTheManagementListener(t *testing.T) {
	t.Parallel()

	shard := shardtest.Start(t, shardtest.Options{})
	require.NotEqual(t, shard.URL, shard.ManagementURL)

	_, err := debug.Pause(t.Context(), shardclient.Management{URL: shard.URL}.Debug(), "game")
	require.ErrorContains(t, err, "serves no debug service")
	require.ErrorContains(t, err, "management listener")
	require.ErrorContains(t, err, "management_address")
	assert.True(t, shardclient.NotServed(err), "%v", err)

	_, paused := shard.Tick()
	assert.False(t, paused)

	msg, err := debug.Pause(t.Context(), shard.Management().Debug(), "game")
	require.NoError(t, err)
	assert.Contains(t, msg.Message, `Paused instance "game"`)

	_, paused = shard.Tick()
	assert.True(t, paused)
}

// TestDebugNeedsTheManagementToken verifies that a shard started with a management token refuses
// the debugger without it or with a wrong token, naming the token env var, and accepts the right
// token.
func TestDebugNeedsTheManagementToken(t *testing.T) {
	t.Parallel()

	shard := shardtest.Start(t, shardtest.Options{ManagementToken: "s3cret"})
	without := shardclient.Management{URL: shard.ManagementURL}

	_, err := debug.Pause(t.Context(), without.Debug(), "game")
	require.Error(t, err)
	assert.Equal(t, connect.CodeUnauthenticated, connect.CodeOf(err))
	require.ErrorContains(t, err, "needs the operator's token")
	require.ErrorContains(t, err, shardclient.TokenEnv)
	assert.NotContains(t, err.Error(), "serves no debug service")

	_, paused := shard.Tick()
	assert.False(t, paused)

	_, err = debug.Pause(
		t.Context(),
		shardclient.Management{URL: shard.ManagementURL, Token: "guess"}.Debug(),
		"game",
	)
	require.ErrorContains(t, err, "refused the token it was sent")

	msg, err := debug.StepTicks(4)(t.Context(), shard.Management().Debug(), "game")
	require.NoError(t, err)
	assert.Contains(t, msg.Message, `Paused and stepped instance "game" 4 ticks`)

	_, paused = shard.Tick()
	assert.True(t, paused)
}
