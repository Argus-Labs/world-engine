package debugger

import (
	"context"
	"strings"
	"testing"

	"github.com/alecthomas/kong"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/cli/internal/debug"
	"github.com/argus-labs/world-engine/cli/internal/shardclient"
	"github.com/argus-labs/world-engine/cli/internal/shardtest"
)

// parse reads the live command line without the world prefix.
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

	// With no flags the live commands target world dev, and a step is one tick.
	cmd, err := parse(t, "step")
	require.NoError(t, err)
	assert.Equal(t, Endpoint{}, cmd.Step.Endpoint)
	assert.Equal(t, uint32(1), cmd.Step.count())
	assert.Empty(t, cmd.Step.Instances)

	cmd, err = parse(
		t,
		"step",
		"--url",
		"http://127.0.0.1:5001",
		"--token",
		"s3cret",
		"--ticks",
		"40",
	)
	require.NoError(t, err)
	assert.Equal(
		t,
		Endpoint{URL: "http://127.0.0.1:5001", Token: "s3cret"},
		cmd.Step.Endpoint,
	)
	assert.Equal(t, uint32(40), cmd.Step.count())
	assert.Empty(t, cmd.Step.Instances)

	// Every command takes the endpoint flags.
	for _, verb := range []string{"pause", "resume", "reset"} {
		_, err = parse(t, verb, "--url", "http://127.0.0.1:5001", "--token", "s3cret")
		require.NoError(t, err, verb)
	}
}

func TestConnectionTargets(t *testing.T) {
	t.Parallel()

	at := Endpoint{URL: "http://127.0.0.1:5000"}

	// A shard at a URL needs no world.toml: the test's directory has none.
	targets, err := at.targets(t.Context())
	require.NoError(t, err)
	assert.Equal(t, []debugTarget{{instanceID: "http://127.0.0.1:5000", url: "http://127.0.0.1:5000"}}, targets)

	// One name is how the result is reported.
	at.Instances = []string{"game"}
	targets, err = at.targets(t.Context())
	require.NoError(t, err)
	assert.Equal(t, []debugTarget{{instanceID: "game", url: "http://127.0.0.1:5000"}}, targets)

	at.Instances = []string{"game", "lobby"}
	_, err = at.targets(t.Context())
	require.ErrorContains(t, err, "--url addresses one shard, and 2 were named")

	// Without a URL the shards are the ones world.toml declares.
	_, err = noContainers.targets(t.Context())
	require.ErrorContains(t, err, "world.toml")
}

// TestDebugCommandsOnAV2Shard verifies that `world pause|step|resume|reset --url` drive a World
// shard at its management listener.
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
	require.NoError(t, pause.run(ctx, "pause", debug.Pause))

	at, paused := shard.Tick()
	require.True(t, paused)

	step := parsed("step", "40").Step
	require.NoError(t, step.run(ctx, "step", debug.StepTicks(step.count())))

	stepped, paused := shard.Tick()
	assert.Equal(t, at+40, stepped)
	assert.True(t, paused)

	one := parsed("step").Step
	require.NoError(t, one.run(ctx, "step", debug.StepTicks(one.count())))

	stepped, _ = shard.Tick()
	assert.Equal(t, at+41, stepped)

	reset := parsed("reset").Reset
	require.NoError(t, reset.run(ctx, "reset", debug.Reset))

	_, paused = shard.Tick()
	assert.True(t, paused, "a reset leaves the shard paused")

	resume := parsed("resume").Resume
	require.NoError(t, resume.run(ctx, "resume", debug.Resume))

	running, paused := shard.Tick()
	assert.False(t, paused)
	shard.WaitForTick(running + 5)
}

// TestDebugCommandsOnTheManagementListener verifies that `world pause --url` reaches a World shard
// at its management listener and not at the player address, and takes the listener's token from
// --token or WORLD_MANAGEMENT_TOKEN. Not parallel: it sets the variable.
func TestDebugCommandsOnTheManagementListener(t *testing.T) {
	t.Setenv(shardclient.TokenEnv, "")

	shard := shardtest.Start(t, shardtest.Options{ManagementToken: "s3cret"})
	ctx := t.Context()

	pause := func(args ...string) error {
		t.Helper()

		cmd, err := parse(t, append([]string{"pause"}, args...)...)
		require.NoError(t, err)

		return cmd.Pause.run(ctx, "pause", debug.Pause)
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
	require.NoError(t, cmd.Resume.run(ctx, "resume", debug.Resume))
	require.False(t, paused())

	// The token from the environment, as the shard itself reads it.
	t.Setenv(shardclient.TokenEnv, "s3cret")

	cmd, err = parse(t, "pause", "--url", shard.ManagementURL)
	require.NoError(t, err)
	assert.Equal(t, "s3cret", cmd.Pause.Token)
	require.NoError(t, cmd.Pause.run(ctx, "pause", debug.Pause))
	require.True(t, paused())
}

// TestDebugCommandsOnAWorldsShard verifies that with --docker the CLI reaches an instance at the
// management listener its container publishes, with the container's token.
func TestDebugCommandsOnAWorldsShard(t *testing.T) {
	t.Setenv(shardclient.TokenEnv, "")

	shard := shardtest.Start(t, shardtest.Options{ManagementToken: "c0nta1ner"})
	t.Chdir(dirWithToml(t, `organization = "o"
project = "demo"

[[shards]]
id = "game"
`))

	world := Endpoint{
		Docker: true,
		management: func(_ context.Context, project, instance string) (shardclient.Management, error) {
			require.Equal(t, "demo", project)
			require.Equal(t, "game", instance)

			return shard.Management(), nil
		},
	}

	require.NoError(t, world.run(t.Context(), "pause", debug.Pause))

	_, paused := shard.Tick()
	require.True(t, paused, "world pause --docker left the shard running")

	world.Instances = []string{"game"}
	require.NoError(t, world.run(t.Context(), "resume", debug.Resume))

	_, paused = shard.Tick()
	require.False(t, paused)
}

// TestDebugOfAWorldsShardSaysWhyNothingAnswers verifies that failures on a Docker instance's
// management listener explain the cause without leaking the bearer token, and that a container
// without a published management listener tells the operator to restart with this CLI.
func TestDebugOfAWorldsShardSaysWhyNothingAnswers(t *testing.T) {
	t.Parallel()

	shard := shardtest.Start(t, shardtest.Options{})

	// A port nothing listens on: the listener's own, closed.
	closed := shardtest.Start(t, shardtest.Options{})
	closed.Stop()

	at := shardclient.Management{URL: closed.ManagementURL, Token: "s3cr3t-token"}
	ep := Endpoint{Docker: true}

	results := ep.runTargets(t.Context(), []debugTarget{
		{instanceID: "game", url: at.URL, at: at, api: shard.URL},
	}, debug.Pause)
	require.Len(t, results, 1)
	require.False(t, results[0].OK)
	assert.Contains(t, results[0].Message, strings.TrimPrefix(closed.ManagementURL, "http://"))
	assert.NotContains(t, results[0].Message, at.Token, "an error prints no token")

	// Pointed at the player address, which answers 404: explain where DebugService lives.
	playerAt := shardclient.Management{URL: shard.URL, Token: "s3cr3t-token"}
	results = ep.runTargets(t.Context(), []debugTarget{
		{instanceID: "game", url: playerAt.URL, at: playerAt, api: shard.URL},
	}, debug.Pause)
	require.Len(t, results, 1)
	require.False(t, results[0].OK)
	assert.Contains(t, results[0].Message, "serves no debug service")
	assert.Contains(t, results[0].Message, "WORLD_DEBUG=true")
	assert.NotContains(t, results[0].Message, playerAt.Token, "an error prints no token")

	// A container from before the listener was published: no management listener URL.
	results = ep.runTargets(t.Context(), []debugTarget{
		{instanceID: "game", url: shard.URL, api: shard.URL},
	}, debug.Pause)
	require.Len(t, results, 1)
	require.False(t, results[0].OK)
	assert.Contains(t, results[0].Message, "no management listener")
	assert.Contains(t, results[0].Message, "start the world again with this CLI")

	_, paused := shard.Tick()
	assert.False(t, paused)
}
