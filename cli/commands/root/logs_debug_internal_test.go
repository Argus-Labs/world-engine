package root

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/proto/gen/go/worldengine/cardinal/v1/cardinalv1connect"

	"github.com/argus-labs/world-engine/cli/internal/debug"
	"github.com/argus-labs/world-engine/cli/internal/shardtest"
)

// The tail view's debug hotkeys drive a shard on the Cardinal host: the shard `world start` runs
// for a project of today's templates, at the management listener its container publishes, with
// its token. They pause it, step it and resume it, and say that a reset needs the host's debug
// module when the game has none.
func TestDebugHotkeysOnAShardOnTheCardinalHost(t *testing.T) {
	t.Parallel()

	shard := shardtest.Start(t, shardtest.Options{ManagementToken: "c0nta1ner"})
	actions := debugActionsAt(func(context.Context) cardinalv1connect.DebugServiceClient {
		return debug.DialInstance(shard.Management(), shard.URL, debug.ProtocolAuto)
	}, "game")

	run := func(label string) (string, error) {
		t.Helper()

		for _, action := range actions {
			if action.Binding.Help().Desc == label {
				return action.Run(t.Context())
			}
		}

		require.FailNowf(t, "no such hotkey", "%s", label)

		return "", nil
	}

	msg, err := run("pause")
	require.NoError(t, err)
	assert.Contains(t, msg, `Paused instance "game"`)

	at, paused := shard.Tick()
	require.True(t, paused, "the pause hotkey left the shard running")

	_, err = run("step")
	require.NoError(t, err)

	stepped, paused := shard.Tick()
	assert.Equal(t, at+1, stepped)
	assert.True(t, paused, "a step leaves the shard paused")

	// The template's game has no debug module: the reset says what is missing.
	_, err = run("reset")
	require.ErrorContains(t, err, "host.DebugModule()")

	msg, err = run("resume")
	require.NoError(t, err)
	assert.Equal(t, `Resumed instance "game"`, msg)

	_, paused = shard.Tick()
	assert.False(t, paused)
}
