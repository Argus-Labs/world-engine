package debugger

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/rotisserie/eris"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/proto/gen/go/worldengine/cardinal/v1/cardinalv1connect"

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

// noContainers is the connection of the debug commands with no flags, in a world whose
// containers publish no management listener: no test reaches Docker.
var noContainers = Connection{management: noManagement}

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
			_ context.Context, _ cardinalv1connect.DebugServiceClient, instanceID string,
		) (debug.Result, error) {
			mu.Lock()

			called = append(called, instanceID)
			mu.Unlock()

			return debug.Result{Message: "OK"}, nil
		}

		err := noContainers.run(context.Background(), []string{"game-2", "meta"}, "test", action)

		require.NoError(t, err)
		assert.ElementsMatch(t, []string{"game-2", "meta"}, called)
	})

	t.Run("unknown instance prevents every action", func(t *testing.T) {
		var calls atomic.Int32

		action := func(
			_ context.Context, _ cardinalv1connect.DebugServiceClient, _ string,
		) (debug.Result, error) {
			calls.Add(1)
			return debug.Result{}, nil
		}

		err := noContainers.run(context.Background(), []string{"game", "nope"}, "pause", action)

		require.Error(t, err)
		assert.ErrorContains(t, err, `"nope"`)
		assert.Zero(t, calls.Load())
	})

	t.Run("partial failure attempts every instance", func(t *testing.T) {
		var (
			mu     sync.Mutex
			called []string
		)

		action := func(
			_ context.Context, _ cardinalv1connect.DebugServiceClient, instanceID string,
		) (debug.Result, error) {
			mu.Lock()

			called = append(called, instanceID)
			mu.Unlock()

			if instanceID == "meta" {
				return debug.Result{}, eris.New("timeout")
			}

			return debug.Result{Message: "OK"}, nil
		}

		err := noContainers.run(context.Background(), nil, "step", action)

		require.Error(t, err)
		assert.ErrorContains(t, err, "1 of 3")
		assert.ErrorContains(t, err, "step")
		assert.ElementsMatch(t, []string{"game", "game-2", "meta"}, called)
	})
}
