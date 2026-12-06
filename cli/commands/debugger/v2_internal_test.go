package debugger

import (
	"testing"

	"github.com/alecthomas/kong"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/cli/internal/debug"
	"github.com/argus-labs/world-engine/cli/internal/shardtest"
)

// parse reads a `world debug` command line.
func parse(t *testing.T, args ...string) (*Cmd, error) {
	t.Helper()

	var cmd Cmd

	parser, err := kong.New(&cmd, kong.Exit(func(int) {}))
	require.NoError(t, err)

	_, err = parser.Parse(args)

	return &cmd, err
}

func TestDebugFlags(t *testing.T) {
	t.Parallel()

	// With no flags a command addresses the shards of world.toml and asks each what it speaks,
	// and a step is one tick.
	cmd, err := parse(t, "step")
	require.NoError(t, err)
	assert.Equal(t, Connection{Protocol: "auto"}, cmd.Step.Connection)
	assert.Equal(t, uint32(1), cmd.Step.Ticks)
	assert.Empty(t, cmd.Step.Instances)

	cmd, err = parse(
		t,
		"step",
		"--url",
		"http://127.0.0.1:5000",
		"--protocol",
		"v2",
		"--ticks",
		"40",
		"--shards",
		"game",
	)
	require.NoError(t, err)
	assert.Equal(t, Connection{URL: "http://127.0.0.1:5000", Protocol: "v2"}, cmd.Step.Connection)
	assert.Equal(t, uint32(40), cmd.Step.Ticks)
	assert.Equal(t, []string{"game"}, cmd.Step.Instances)

	// Every command takes the connection flags.
	for _, verb := range []string{"pause", "resume", "reset"} {
		_, err = parse(t, verb, "--url", "http://127.0.0.1:5000", "--protocol", "v1")
		require.NoError(t, err, verb)
	}

	_, err = parse(t, "pause", "--protocol", "v3")
	require.ErrorContains(t, err, `--protocol must be one of "auto","v1","v2"`)
}

func TestConnectionTargets(t *testing.T) {
	t.Parallel()

	at := Connection{URL: "http://127.0.0.1:5000"}

	// A shard at a URL needs no world.toml: the test's directory has none.
	targets, err := at.targets(nil)
	require.NoError(t, err)
	assert.Equal(t, []debugTarget{{instanceID: "http://127.0.0.1:5000", url: "http://127.0.0.1:5000"}}, targets)

	// One name is how the result is reported.
	targets, err = at.targets([]string{"game"})
	require.NoError(t, err)
	assert.Equal(t, []debugTarget{{instanceID: "game", url: "http://127.0.0.1:5000"}}, targets)

	_, err = at.targets([]string{"game", "lobby"})
	require.ErrorContains(t, err, "--url addresses one shard, and 2 were named")

	// Without a URL the shards are the ones world.toml declares.
	_, err = Connection{}.targets(nil)
	require.ErrorContains(t, err, "world.toml")

	require.ErrorContains(t, Connection{Protocol: "v3"}.run(t.Context(), nil, "pause", debug.Pause), "protocol must be")
}

// TestDebugCommandsOnAV2Shard: `world debug pause|step|resume|reset --url` drive a shard on the
// new runtime, which the command finds out by asking it.
func TestDebugCommandsOnAV2Shard(t *testing.T) {
	t.Parallel()

	shard := shardtest.Start(t, shardtest.Options{Resettable: true})

	parsed := func(args ...string) *Cmd {
		cmd, err := parse(t, append(args, "--url", shard.URL)...)
		require.NoError(t, err)

		return cmd
	}

	ctx := t.Context()

	pause := parsed("pause").Pause
	require.NoError(t, pause.run(ctx, pause.Instances, "pause", debug.Pause))

	at, paused := shard.Tick()
	require.True(t, paused)

	step := parsed("step", "--ticks", "40").Step
	require.NoError(t, step.run(ctx, step.Instances, "step", debug.StepTicks(step.Ticks)))

	stepped, paused := shard.Tick()
	assert.Equal(t, at+40, stepped)
	assert.True(t, paused)

	one := parsed("step", "--protocol", "v2").Step
	require.NoError(t, one.run(ctx, one.Instances, "step", debug.StepTicks(one.Ticks)))

	stepped, _ = shard.Tick()
	assert.Equal(t, at+41, stepped)

	reset := parsed("reset").Reset
	require.NoError(t, reset.run(ctx, reset.Instances, "reset", debug.Reset))

	_, paused = shard.Tick()
	assert.True(t, paused, "a reset leaves the shard paused")

	resume := parsed("resume").Resume
	require.NoError(t, resume.run(ctx, resume.Instances, "resume", debug.Resume))

	running, paused := shard.Tick()
	assert.False(t, paused)
	shard.WaitForTick(running + 5)

	// Forced to the first Cardinal's service, which this shard does not serve, the command fails.
	wrong := parsed("pause", "--protocol", "v1").Pause
	require.ErrorContains(
		t,
		wrong.run(ctx, wrong.Instances, "pause", debug.Pause),
		"1 of 1 instance(s) failed to pause",
	)

	_, paused = shard.Tick()
	assert.False(t, paused)
}
