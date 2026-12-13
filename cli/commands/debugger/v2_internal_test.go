package debugger

import (
	"context"
	"testing"

	"github.com/alecthomas/kong"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/cli/internal/debug"
	"github.com/argus-labs/world-engine/cli/internal/shardclient"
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
		"http://127.0.0.1:5001",
		"--token",
		"s3cret",
		"--protocol",
		"v2",
		"--ticks",
		"40",
		"--shards",
		"game",
	)
	require.NoError(t, err)
	assert.Equal(t, Connection{URL: "http://127.0.0.1:5001", Token: "s3cret", Protocol: "v2"}, cmd.Step.Connection)
	assert.Equal(t, uint32(40), cmd.Step.Ticks)
	assert.Equal(t, []string{"game"}, cmd.Step.Instances)

	// Every command takes the connection flags.
	for _, verb := range []string{"pause", "resume", "reset"} {
		_, err = parse(t, verb, "--url", "http://127.0.0.1:5000", "--token", "s3cret", "--protocol", "v1")
		require.NoError(t, err, verb)
	}

	_, err = parse(t, "pause", "--protocol", "v3")
	require.ErrorContains(t, err, `--protocol must be one of "auto","v1","v2"`)
}

func TestConnectionTargets(t *testing.T) {
	t.Parallel()

	at := Endpoint{URL: "http://127.0.0.1:5000"}

	// A shard at a URL needs no world.toml: the test's directory has none.
	targets, err := at.targets(t.Context(), nil)
	require.NoError(t, err)
	assert.Equal(t, []debugTarget{{instanceID: "http://127.0.0.1:5000", url: "http://127.0.0.1:5000"}}, targets)

	// One name is how the result is reported.
	targets, err = at.targets(t.Context(), []string{"game"})
	require.NoError(t, err)
	assert.Equal(t, []debugTarget{{instanceID: "game", url: "http://127.0.0.1:5000"}}, targets)

	_, err = at.targets(t.Context(), []string{"game", "lobby"})
	require.ErrorContains(t, err, "--url addresses one shard, and 2 were named")

	// Without a URL the shards are the ones world.toml declares.
	_, err = noContainers.targets(t.Context(), nil)
	require.ErrorContains(t, err, "world.toml")

	require.ErrorContains(t, Connection{Protocol: "v3"}.run(t.Context(), nil, "pause", debug.Pause), "protocol must be")
}

// TestDebugCommandsOnAV2Shard: `world debug pause|step|resume|reset --url` drive a shard on the
// new runtime at its management listener, which the command finds out by asking it.
func TestDebugCommandsOnAV2Shard(t *testing.T) {
	t.Parallel()

	shard := shardtest.Start(t, shardtest.Options{Resettable: true})

	parsed := func(args ...string) *Cmd {
		cmd, err := parse(t, append(args, "--url", shard.ManagementURL)...)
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

// TestDebugCommandsOnTheManagementListener: `world debug --url` reaches a shard on the new
// runtime at its management listener and not at the address players reach, and takes the
// listener's token from --token or from WORLD_MANAGEMENT_TOKEN; without it the shard refuses
// it. Not parallel: it sets the variable.
func TestDebugCommandsOnTheManagementListener(t *testing.T) {
	t.Setenv(shardclient.TokenEnv, "")

	shard := shardtest.Start(t, shardtest.Options{ManagementToken: "s3cret"})
	ctx := t.Context()

	pause := func(args ...string) error {
		t.Helper()

		cmd, err := parse(t, append([]string{"pause"}, args...)...)
		require.NoError(t, err)

		return cmd.Pause.run(ctx, cmd.Pause.Instances, "pause", debug.Pause)
	}

	paused := func() bool {
		t.Helper()

		_, paused := shard.Tick()

		return paused
	}

	// The address players reach serves no debug service, with the token or without.
	require.ErrorContains(t, pause("--url", shard.URL, "--token", "s3cret"), "1 of 1 instance(s) failed to pause")
	require.False(t, paused())

	// The management listener without the token, or with another, refuses.
	require.ErrorContains(t, pause("--url", shard.ManagementURL), "1 of 1 instance(s) failed to pause")
	require.ErrorContains(t, pause("--url", shard.ManagementURL, "--token", "guess"), "failed to pause")
	require.False(t, paused())

	require.NoError(t, pause("--url", shard.ManagementURL, "--token", "s3cret"))
	require.True(t, paused())

	cmd, err := parse(t, "resume", "--url", shard.ManagementURL, "--token", "s3cret")
	require.NoError(t, err)
	require.NoError(t, cmd.Resume.run(ctx, cmd.Resume.Instances, "resume", debug.Resume))
	require.False(t, paused())

	// The token from the environment, as the shard itself reads it.
	t.Setenv(shardclient.TokenEnv, "s3cret")

	cmd, err = parse(t, "pause", "--url", shard.ManagementURL)
	require.NoError(t, err)
	assert.Equal(t, "s3cret", cmd.Pause.Token)
	require.NoError(t, cmd.Pause.run(ctx, cmd.Pause.Instances, "pause", debug.Pause))
	require.True(t, paused())
}

// TestDebugCommandsOnAWorldsShard: with no --url, `world debug` reaches an instance of the
// world at the management listener its container publishes, with the token the container keeps,
// and not through the edge, which a shard on the new runtime serves no debug service on.
func TestDebugCommandsOnAWorldsShard(t *testing.T) {
	t.Setenv(shardclient.TokenEnv, "")

	shard := shardtest.Start(t, shardtest.Options{ManagementToken: "c0nta1ner"})
	t.Chdir(dirWithToml(t, `organization = "o"
project = "demo"

[[shards]]
id = "game"
`))

	world := Connection{
		Protocol: "auto",
		management: func(_ context.Context, project, instance string) (shardclient.Management, error) {
			require.Equal(t, "demo", project)
			require.Equal(t, "game", instance)

			return shard.Management(), nil
		},
	}

	require.NoError(t, world.run(t.Context(), nil, "pause", debug.Pause))

	_, paused := shard.Tick()
	require.True(t, paused, "world debug pause left the shard running")

	require.NoError(t, world.run(t.Context(), []string{"game"}, "resume", debug.Resume))

	_, paused = shard.Tick()
	require.False(t, paused)
}

// TestDebugOfAWorldsShardSaysWhyNothingAnswers: an instance whose management listener does not
// answer, a shard that binds none without WORLD_DEBUG, is asked at its edge address as the
// first Cardinal's, and when that serves no debug service either the error says both.
func TestDebugOfAWorldsShardSaysWhyNothingAnswers(t *testing.T) {
	t.Parallel()

	shard := shardtest.Start(t, shardtest.Options{})

	// A port nothing listens on: the listener's own, closed.
	closed := shardtest.Start(t, shardtest.Options{})
	closed.Stop()

	at := shardclient.Management{URL: closed.ManagementURL, Token: "s3cr3t-token"}
	client := debug.DialInstance(at, shard.URL, debug.ProtocolAuto)

	_, err := debug.Pause(t.Context(), client, "game")
	require.ErrorContains(t, err, "the shard serves no debug service: its management listener at "+closed.ManagementURL)
	require.ErrorContains(t, err, "WORLD_DEBUG=true")
	assert.NotContains(t, err.Error(), at.Token, "an error prints no token")

	// A container from before the listener was published: the edge address alone.
	_, err = debug.Pause(
		t.Context(),
		debug.DialInstance(shardclient.Management{}, shard.URL, debug.ProtocolAuto),
		"game",
	)
	require.ErrorContains(t, err, "its container publishes no management listener")

	_, paused := shard.Tick()
	assert.False(t, paused)
}
