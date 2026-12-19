package debugger

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/proto/gen/go/worldengine/world/v3/worldv3connect"

	"github.com/argus-labs/world-engine/cli/internal/debug"
	"github.com/argus-labs/world-engine/cli/internal/docker"
	"github.com/argus-labs/world-engine/cli/internal/local"
	"github.com/argus-labs/world-engine/cli/internal/shardclient"
	"github.com/argus-labs/world-engine/cli/internal/worldtoml"
)

// noManagement is a world whose shard containers publish no management listener.
func noManagement(context.Context, string, string) (shardclient.Management, error) {
	return shardclient.Management{}, docker.ErrNoManagement
}

// stubManagement returns a placeholder management listener without reaching Docker.
func stubManagement(context.Context, string, string) (shardclient.Management, error) {
	return shardclient.Management{URL: "http://127.0.0.1:5001"}, nil
}

// noContainers is an endpoint for a Docker project whose containers publish no management
// listener: no test reaches Docker.
var noContainers = Endpoint{Docker: true, management: noManagement}

// stubContainers is an endpoint for a Docker project whose containers publish a stub management
// listener: no test reaches Docker.
var stubContainers = Endpoint{Docker: true, management: stubManagement}

const poolWorldToml = `organization = "test-org"
project = "test-project"

[[shards]]
id = "game"
pool_size = 2

[[shards]]
id = "meta"
`

func dirWithToml(t *testing.T, content string) string {
	t.Helper()
	dir := t.TempDir()
	err := os.WriteFile(filepath.Join(dir, worldtoml.FileName), []byte(content), 0o644)
	require.NoError(t, err)

	return dir
}

func TestLocalServerAddresses(t *testing.T) {
	const env = "WORLD_MANAGEMENT_LISTEN"

	for address, want := range map[string]string{
		"":               "http://127.0.0.1:5001",
		"127.0.0.1:6001": "http://127.0.0.1:6001",
		"localhost:7001": "http://localhost:7001",
		"[::1]:8081":     "http://[::1]:8081",
		":9001":          "http://127.0.0.1:9001",
		"0.0.0.0:10001":  "http://127.0.0.1:10001",
		"[::]:11001":     "http://[::1]:11001",
	} {
		t.Setenv(env, address)

		var local Endpoint

		targets, err := local.targets(t.Context())
		require.NoError(t, err)
		assert.Equal(t, []debugTarget{{instanceID: want, url: want}}, targets)
	}

	for _, address := range []string{"bad", "localhost:0", "localhost:65536", "example.com:5001", "192.0.2.1:5001"} {
		t.Setenv(env, address)

		var local Endpoint

		_, err := local.targets(t.Context())
		require.ErrorContains(t, err, "--url", address)
	}

	custom := Endpoint{URL: "http://localhost:6001"}
	targets, err := custom.targets(t.Context())
	require.NoError(t, err)
	assert.Equal(t, custom.URL, targets[0].url)
}

func TestPlayerURLFollowsOnlyLocalListeners(t *testing.T) {
	t.Setenv("WORLD_LISTEN", "")

	var send SendCmd

	url, err := send.playerURL()
	require.NoError(t, err)
	assert.Equal(t, "http://127.0.0.1:5000", url)

	t.Setenv("WORLD_LISTEN", "192.0.2.1:6000")

	_, err = send.playerURL()
	require.ErrorContains(t, err, "--api")

	send.URL = "http://localhost:9001"
	_, err = send.playerURL()
	require.ErrorContains(t, err, "pass --api")

	send.API = "http://localhost:9000"
	url, err = send.playerURL()
	require.NoError(t, err)
	assert.Equal(t, send.API, url)

	send = SendCmd{Docker: true, API: send.API}
	_, err = send.playerURL()
	require.ErrorContains(t, err, "Docker")
}

func TestSendingToMultipleShardsFailsBeforeConnecting(t *testing.T) {
	t.Parallel()

	cmd, err := parse(t, "send", "Collect", "--instance", "game,game-2")
	require.NoError(t, err)
	require.ErrorContains(t, cmd.Send.Run(t.Context()), "select one Docker shard")
}

func TestExplicitInstanceFindsDockerProjectFromSubdirectory(t *testing.T) {
	dir := dirWithToml(t, poolWorldToml)
	child := filepath.Join(dir, "client")
	require.NoError(t, os.Mkdir(child, 0o700))
	t.Chdir(child)

	cmd, err := parse(t, "pause", "--instance", "game-2")
	require.NoError(t, err)

	cmd.Pause.management = noManagement

	targets, err := cmd.Pause.targets(t.Context())
	require.NoError(t, err)
	require.Len(t, targets, 1)
	assert.Equal(t, "game-2", targets[0].instanceID)
	assert.Equal(t, local.ShardAPIURL("test-project", "game-2"), targets[0].api)
}

func TestResolveTargets(t *testing.T) {
	t.Parallel()

	t.Run("pairs selected instances with their URLs", func(t *testing.T) {
		t.Parallel()
		dir := dirWithToml(t, poolWorldToml)

		// game-2's container publishes a management listener, meta's none.
		lookup := func(_ context.Context, project, instance string) (shardclient.Management, error) {
			if project == "test-project" && instance == "game-2" {
				return shardclient.Management{URL: "http://127.0.0.1:15002", Token: "t0k3n"}, nil
			}

			return shardclient.Management{}, docker.ErrNoManagement
		}

		targets, err := resolveTargets(t.Context(), dir, []string{"game-2", "meta"}, lookup)

		require.NoError(t, err)
		assert.Equal(t, []debugTarget{
			{
				instanceID: "game-2",
				url:        "http://127.0.0.1:15002",
				at:         shardclient.Management{URL: "http://127.0.0.1:15002", Token: "t0k3n"},
				api:        local.ShardAPIURL("test-project", "game-2"),
			},
			{
				instanceID: "meta",
				url:        local.ShardAPIURL("test-project", "meta"),
				api:        local.ShardAPIURL("test-project", "meta"),
			},
		}, targets)
	})

	t.Run("missing world.toml", func(t *testing.T) {
		t.Parallel()

		_, err := resolveTargets(t.Context(), t.TempDir(), nil, noManagement)

		require.Error(t, err)
		assert.ErrorContains(t, err, worldtoml.FileName)
	})
}

func TestRunDebugAction(t *testing.T) {
	dir := dirWithToml(t, poolWorldToml)
	t.Chdir(dir)

	t.Run("runs on selected instances", func(t *testing.T) {
		var (
			mu     sync.Mutex
			called []string
		)

		action := func(
			_ context.Context, _ worldv3connect.DebugServiceClient, instanceID string,
		) (debug.Result, error) {
			mu.Lock()

			called = append(called, instanceID)
			mu.Unlock()

			return debug.Result{Message: "OK"}, nil
		}

		world := stubContainers
		world.Instances = []string{"game-2", "meta"}

		err := world.run(t.Context(), "test", action)

		require.NoError(t, err)
		assert.ElementsMatch(t, []string{"game-2", "meta"}, called)
	})

	t.Run("unknown instance prevents every action", func(t *testing.T) {
		var calls atomic.Int32

		action := func(
			_ context.Context, _ worldv3connect.DebugServiceClient, _ string,
		) (debug.Result, error) {
			calls.Add(1)
			return debug.Result{}, nil
		}

		world := stubContainers
		world.Instances = []string{"game", "nope"}

		err := world.run(t.Context(), "pause", action)

		require.Error(t, err)
		require.ErrorContains(t, err, `"nope"`)
		assert.Zero(t, calls.Load())
	})

	t.Run("partial failure attempts every instance", func(t *testing.T) {
		var (
			mu     sync.Mutex
			called []string
		)

		action := func(
			_ context.Context, _ worldv3connect.DebugServiceClient, instanceID string,
		) (debug.Result, error) {
			mu.Lock()

			called = append(called, instanceID)
			mu.Unlock()

			if instanceID == "meta" {
				return debug.Result{}, errors.New("timeout")
			}

			return debug.Result{Message: "OK"}, nil
		}

		err := stubContainers.run(t.Context(), "step", action)

		require.Error(t, err)
		require.ErrorContains(t, err, "1 of 3")
		require.ErrorContains(t, err, "step")
		assert.ElementsMatch(t, []string{"game", "game-2", "meta"}, called)
	})

	t.Run("missing management listener fails without calling action", func(t *testing.T) {
		var calls atomic.Int32

		action := func(
			_ context.Context, _ worldv3connect.DebugServiceClient, _ string,
		) (debug.Result, error) {
			calls.Add(1)
			return debug.Result{Message: "OK"}, nil
		}

		world := noContainers
		world.Instances = []string{"game"}

		err := world.run(t.Context(), "pause", action)

		require.Error(t, err)
		require.ErrorContains(t, err, "1 of 1")
		assert.Zero(t, calls.Load())
	})
}
