package root

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/cli/internal/local"
	"github.com/argus-labs/world-engine/cli/internal/shardclient"
	"github.com/argus-labs/world-engine/cli/internal/shardtest"
)

// The tail view's debug hotkeys drive a shard on the World host: the shard `world start` runs
// for a project of today's templates, at the management listener its container publishes, with
// its token. They pause it, step it and resume it, and say that a reset needs the host's debug
// module when the game has none.
func TestDebugHotkeysOnAShardOnTheWorldHost(t *testing.T) {
	t.Parallel()

	shard := shardtest.Start(t, shardtest.Options{ManagementToken: "c0nta1ner"})
	actions := debugActionsAt(func(_ context.Context, instance string) (shardclient.Management, error) {
		assert.Equal(t, "game", instance)

		return shard.Management(), nil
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
	require.ErrorContains(t, err, "server.DebugModule()")

	msg, err = run("resume")
	require.NoError(t, err)
	assert.Equal(t, `Resumed instance "game"`, msg)

	_, paused = shard.Tick()
	assert.False(t, paused)
}

func TestDebugHotkeysReportMissingManagementListener(t *testing.T) {
	t.Parallel()

	// Lookup error surfaces with restart guidance and preserves the cause.
	cause := errors.New("container missing")
	errored := debugActionsAt(func(context.Context, string) (shardclient.Management, error) {
		return shardclient.Management{}, cause
	}, "game")
	_, err := errored[0].Run(t.Context())
	require.ErrorIs(t, err, cause)
	require.ErrorContains(t, err, `instance "game" has no management listener`)
	require.ErrorContains(t, err, "start the world again with this CLI")

	// Empty management URL also reports restart guidance without dialing.
	empty := debugActionsAt(func(context.Context, string) (shardclient.Management, error) {
		return shardclient.Management{}, nil
	}, "game")
	_, err = empty[0].Run(t.Context())
	require.ErrorContains(t, err, `instance "game" has no management listener`)
	require.ErrorContains(t, err, "start the world again with this CLI")

	// Tailing all shards has no single target to control; a single shard gets all 4 hotkeys.
	var rt local.Runtime
	assert.Nil(t, debugActions(&rt, nil))

	streamer, reloadFn, extras := dispatchLogTarget(&rt, &logTarget{Instance: "game"}, nil)
	assert.NotNil(t, streamer)
	assert.NotNil(t, reloadFn)
	assert.Len(t, extras, 4)
}
