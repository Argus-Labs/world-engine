package shardv2_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/pkg/next/cardinal/wire"
	cardinalv2 "github.com/argus-labs/world-engine/proto/gen/go/worldengine/cardinal/v2"

	"github.com/argus-labs/world-engine/cli/internal/shardtest"
	"github.com/argus-labs/world-engine/cli/internal/shardv2"
)

// nicknames returns the nicknames of the players the shard holds, in table order.
func nicknames(t *testing.T, client *shardv2.Client) []string {
	t.Helper()

	res, err := client.Debug.GetState(t.Context(), connect.NewRequest(&cardinalv2.GetStateRequest{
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

func TestDescribe(t *testing.T) {
	t.Parallel()

	shard := shardtest.Start(t, shardtest.Options{})
	client := shardv2.New(shard.URL+"/", shardv2.Management{URL: shard.ManagementURL + "/"})

	desc, err := client.Describe(t.Context())
	require.NoError(t, err)

	assert.Equal(t, uint32(shardtest.TickRate), desc.GetTickRate())
	assert.Equal(t, uint32(1), desc.GetProtocolEpoch())
	assert.Equal(t, []string{"game.AttackPlayer", "game.CreatePlayer"}, desc.Schema.Names(wire.KindCommand))
	assert.Len(t, desc.GetSystems(), 5)

	tick, paused, err := client.Status(t.Context())
	require.NoError(t, err)
	assert.False(t, paused)
	assert.LessOrEqual(t, tick, shard.WaitForTick(tick))
}

// TestDescribeOfWhatIsNotSuchAShard: an address that answers and does not serve the service is
// told from one that does not answer at all.
func TestDescribeOfWhatIsNotSuchAShard(t *testing.T) {
	t.Parallel()

	other := httptest.NewServer(http.NotFoundHandler())
	t.Cleanup(other.Close)

	_, err := shardv2.New("", shardv2.Management{URL: other.URL}).Describe(t.Context())
	require.Error(t, err)
	assert.True(t, shardv2.NotServed(err), "%v", err)

	// Nothing listens here any more.
	gone := httptest.NewServer(http.NotFoundHandler())
	gone.Close()

	_, err = shardv2.New("", shardv2.Management{URL: gone.URL}).Describe(t.Context())
	require.Error(t, err)
	assert.False(t, shardv2.NotServed(err), "%v", err)
}

// TestSendCommand: a command given as JSON runs on the shard under the caller's identity, and
// what the shard made of it comes back: ok, or the system's own rejection.
func TestSendCommand(t *testing.T) {
	t.Parallel()

	shard := shardtest.Start(t, shardtest.Options{})
	client := shard.Client()

	desc, err := client.Describe(t.Context())
	require.NoError(t, err)

	name, reply, err := client.SendCommand(t.Context(), desc, "CreatePlayer", []byte(`{"Nickname": "ada"}`),
		shardv2.AsPlayer("tester"))
	require.NoError(t, err)

	assert.Equal(t, "game.CreatePlayer", name)
	assert.True(t, reply.OK(), "%+v", reply)
	assert.Equal(t, "ok", reply.CodeName())
	assert.False(t, reply.Queued)
	assert.Positive(t, reply.Tick)
	assert.Contains(t, nicknames(t, client), "ada")

	// The same identity again, on another session: the second command runs too, with a
	// sequence number of its own, and the system rejects it.
	_, again, err := client.SendCommand(t.Context(), desc, "game.CreatePlayer", []byte(`{"Nickname": "ada"}`),
		shardv2.AsPlayer("tester"))
	require.NoError(t, err)

	assert.False(t, again.OK())
	assert.Equal(t, "rejected", again.CodeName())
	assert.Equal(t, `the nickname "ada" is taken`, again.Message)
	assert.Greater(t, again.Seq, reply.Seq)
	assert.GreaterOrEqual(t, again.Tick, reply.Tick)

	// What cannot be sent is refused here, before anything reaches the shard.
	_, _, err = client.SendCommand(t.Context(), desc, "Jump", []byte(`{}`), shardv2.AsPlayer("tester"))
	require.ErrorIs(t, err, shardv2.ErrUnknownType)

	_, _, err = client.SendCommand(t.Context(), desc, "CreatePlayer", []byte(`{"Name": "bob"}`),
		shardv2.AsPlayer("tester"))
	require.ErrorContains(t, err, "the JSON is not a game.CreatePlayer")
	assert.NotContains(t, nicknames(t, client), "bob")
}

// TestSendCommandToAPausedShard: a paused shard takes the command and runs no tick, so the send
// does not wait for a reply that cannot come; the command runs in the next tick.
func TestSendCommandToAPausedShard(t *testing.T) {
	t.Parallel()

	shard := shardtest.Start(t, shardtest.Options{})
	client := shard.Client()

	desc, err := client.Describe(t.Context())
	require.NoError(t, err)

	paused, err := client.Debug.Pause(t.Context(), connect.NewRequest(&cardinalv2.PauseRequest{}))
	require.NoError(t, err)

	_, reply, err := client.SendCommand(t.Context(), desc, "CreatePlayer", []byte(`{"Nickname": "grace"}`),
		shardv2.AsPlayer("tester"))
	require.NoError(t, err)

	assert.True(t, reply.Queued)
	assert.False(t, reply.OK())
	assert.Equal(t, paused.Msg.GetTickHeight(), reply.Tick)
	assert.NotContains(t, nicknames(t, client), "grace", "no tick has run")

	_, err = client.Debug.Step(t.Context(), connect.NewRequest(&cardinalv2.StepRequest{}))
	require.NoError(t, err)
	assert.Contains(t, nicknames(t, client), "grace")
}

// TestSendWithoutAnIdentityTheShardAccepts: the shard's refusal of the session is the error.
func TestSendWithoutAnIdentityTheShardAccepts(t *testing.T) {
	t.Parallel()

	shard := shardtest.Start(t, shardtest.Options{})
	client := shard.Client()

	desc, err := client.Describe(t.Context())
	require.NoError(t, err)

	_, _, err = client.SendCommand(t.Context(), desc, "CreatePlayer", []byte(`{"Nickname": "eve"}`))
	require.ErrorContains(t, err, "open a session on the shard")
	assert.Equal(t, connect.CodeUnauthenticated, connect.CodeOf(err))
}

// TestTheDebugServiceIsOnTheManagementListener: the shard's debug service answers on its
// management listener and not on the address players reach, which still takes the commands.
func TestTheDebugServiceIsOnTheManagementListener(t *testing.T) {
	t.Parallel()

	shard := shardtest.Start(t, shardtest.Options{})
	require.NotEqual(t, shard.URL, shard.ManagementURL)

	_, err := shardv2.New(shard.URL, shardv2.Management{URL: shard.URL}).Describe(t.Context())
	require.Error(t, err)
	assert.True(t, shardv2.NotServed(err), "%v", err)

	client := shardv2.New(shard.URL, shard.Management())

	desc, err := client.Describe(t.Context())
	require.NoError(t, err)

	_, reply, err := client.SendCommand(t.Context(), desc, "CreatePlayer", []byte(`{"Nickname": "lin"}`),
		shardv2.AsPlayer("tester"))
	require.NoError(t, err)
	assert.True(t, reply.OK(), "%+v", reply)

	// A client of the management listener alone drives the debug service and sends nothing.
	alone := shardv2.New("", shard.Management())

	_, _, err = alone.SendCommand(t.Context(), desc, "CreatePlayer", []byte(`{"Nickname": "max"}`),
		shardv2.AsPlayer("tester"))
	require.ErrorIs(t, err, shardv2.ErrNoSessionAddress)
	assert.NotContains(t, nicknames(t, alone), "max")
}

// TestTheManagementListenersToken: a shard started with a management token refuses a client that
// does not send it, and the error says which setting gives the CLI the token; with the token the
// client gets in.
func TestTheManagementListenersToken(t *testing.T) {
	t.Parallel()

	shard := shardtest.Start(t, shardtest.Options{ManagementToken: "s3cret"})

	_, err := shardv2.New(shard.URL, shardv2.Management{URL: shard.ManagementURL}).Describe(t.Context())
	require.Error(t, err)
	assert.Equal(t, connect.CodeUnauthenticated, connect.CodeOf(err))
	assert.False(t, shardv2.NotServed(err), "a refusal is not an address that serves nothing")
	require.ErrorContains(t, err, "needs the operator's token")
	require.ErrorContains(t, err, shardv2.TokenEnv)
	require.ErrorContains(t, err, "--token")

	wrong := shardv2.Management{URL: shard.ManagementURL, Token: "guess"}
	_, err = shardv2.New(shard.URL, wrong).Describe(t.Context())
	assert.Equal(t, connect.CodeUnauthenticated, connect.CodeOf(err))
	require.ErrorContains(t, err, "refused the token it was sent")
	require.ErrorContains(t, err, shardv2.TokenEnv)
	assert.NotContains(t, err.Error(), "guess", "the error does not repeat the token")

	desc, err := shard.Client().Describe(t.Context())
	require.NoError(t, err)
	assert.Equal(t, uint32(shardtest.TickRate), desc.GetTickRate())

	_, paused, err := shard.Client().Status(t.Context())
	require.NoError(t, err)
	assert.False(t, paused)
}
