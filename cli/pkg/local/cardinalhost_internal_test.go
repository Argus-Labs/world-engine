package local

import (
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"testing"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	cardinalv1 "github.com/argus-labs/world-engine/proto/gen/go/worldengine/cardinal/v1"

	"github.com/argus-labs/world-engine/cli/internal/debug"
	"github.com/argus-labs/world-engine/cli/internal/shardtest"
	"github.com/argus-labs/world-engine/cli/internal/shardv2"
	"github.com/argus-labs/world-engine/cli/pkg/edge"
)

// A shard on the Cardinal host (host.Main) is what `world start` runs for a project of today's
// templates. Docker aside, two things of `world start` stand between a client and the shard: the
// readiness probe, and the edge proxy that serves the shard at /<project>/<instance>. These
// tests put a real host, in this process, behind both.

// The probe is a plain GET of "/", which no service of the host answers: the host must still
// reply, or `world start` would wait out its timeout on a healthy shard.
func TestShardReadyAcceptsAShardOnTheCardinalHost(t *testing.T) {
	t.Parallel()

	shard := shardtest.Start(t, shardtest.Options{})

	_, port, err := net.SplitHostPort(shard.Host.Addr().String())
	require.NoError(t, err)

	n, err := strconv.Atoi(port)
	require.NoError(t, err)

	assert.True(t, shardReady(t.Context(), n), "a serving host must count as ready")
}

// The edge speaks h2c to the shard and strips the route. Behind it the shard takes a command on a
// session stream and answers it, with the clients `world debug` and the MCP tools use. The shard
// is described, paused and resumed on its management listener, which the edge does not carry.
func TestTheEdgeCarriesAShardOnTheCardinalHost(t *testing.T) {
	t.Parallel()

	shard := shardtest.Start(t, shardtest.Options{})

	backend, err := url.Parse(shard.URL)
	require.NoError(t, err)

	proxy := edge.New()
	proxy.SetRoutes(map[string]*url.URL{edge.RouteKey("demo", "game"): backend})

	srv := httptest.NewUnstartedServer(proxy)
	srv.Config.Protocols = new(http.Protocols)
	srv.Config.Protocols.SetHTTP1(true)
	srv.Config.Protocols.SetUnencryptedHTTP2(true)
	srv.Start()
	t.Cleanup(srv.Close)

	routed := srv.URL + "/demo/game"
	client := shardv2.New(routed, shard.Management())

	desc, err := client.Describe(t.Context())
	require.NoError(t, err)
	assert.Equal(t, uint32(shardtest.TickRate), desc.GetTickRate())

	// A command goes out on a session stream and its reply comes back in the frame of the tick
	// that ran it: the proxy must not hold the stream back.
	name, reply, err := client.SendCommand(t.Context(), desc, "tester", "CreatePlayer",
		[]byte(`{"Nickname": "ada"}`), shardv2.AsPlayer("tester"))
	require.NoError(t, err)
	assert.Equal(t, "game.CreatePlayer", name)
	assert.True(t, reply.OK(), "reply %s: %s", reply.CodeName(), reply.Message)

	// The debug client asks the shard which service it speaks.
	dbg := debug.Dial(shard.Management(), debug.ProtocolAuto)

	_, err = dbg.Pause(t.Context(), connect.NewRequest(&cardinalv1.PauseRequest{}))
	require.NoError(t, err)

	_, paused, err := client.Status(t.Context())
	require.NoError(t, err)
	assert.True(t, paused)

	_, err = dbg.Resume(t.Context(), connect.NewRequest(&cardinalv1.ResumeRequest{}))
	require.NoError(t, err)

	_, paused, err = client.Status(t.Context())
	require.NoError(t, err)
	assert.False(t, paused)
}
