package root

import (
	"testing"

	"github.com/alecthomas/kong"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Parse from the root so the tests exercise the public paths and their
// different defaults, without needing a Docker daemon or a running game.
func parseCLI(t *testing.T, args ...string) (*Cmd, error) {
	t.Helper()

	var cli Cmd

	parser, err := kong.New(&cli, kong.Vars{"version": "test"}, kong.Exit(func(int) {}))
	require.NoError(t, err)
	_, err = parser.Parse(args)

	return &cli, err
}

func TestLiveCommandDefaults(t *testing.T) {
	t.Parallel()

	cli, err := parseCLI(t, "dev", "-w")
	require.NoError(t, err)
	assert.True(t, cli.Dev.Watch)

	cli, err = parseCLI(t, "send", "Collect")
	require.NoError(t, err)
	assert.False(t, cli.Live.Send.Docker)
	assert.Equal(t, "dev", cli.Live.Send.Player)
	assert.Equal(t, "{}", cli.Live.Send.Payload)

	cli, err = parseCLI(t, "reset")
	require.NoError(t, err)
	assert.False(t, cli.Live.Reset.Docker)

	cli, err = parseCLI(t, "inspect", "--docker")
	require.NoError(t, err)
	assert.True(t, cli.Live.Inspect.Docker)

	cli, err = parseCLI(t, "pause", "--instance", "game,game-2", "--instance", "lobby")
	require.NoError(t, err)
	assert.True(t, cli.Live.Pause.Docker)
	assert.Equal(t, []string{"game", "game-2", "lobby"}, cli.Live.Pause.Instances)

	cli, err = parseCLI(t, "state", "Score", "--instance", "game")
	require.NoError(t, err)
	assert.True(t, cli.Live.State.Docker)

	cli, err = parseCLI(t, "replay")
	require.NoError(t, err)
	assert.False(t, cli.Replay.Docker)
}

func TestLegacyDebugKeepsItsDestination(t *testing.T) {
	t.Parallel()

	for _, prefix := range []string{"debug", "db"} {
		cli, err := parseCLI(t, prefix, "reset")
		require.NoError(t, err)
		assert.True(t, cli.Debug.Reset.Docker)

		cli, err = parseCLI(t, prefix, "inspect")
		require.NoError(t, err)
		assert.True(t, cli.Debug.Inspect.Docker)

		cli, err = parseCLI(t, prefix, "send", "game.Collect", "--player", "lee", "--local")
		require.NoError(t, err)
		assert.False(t, cli.Debug.Send.Docker)
		assert.Equal(t, "lee", cli.Debug.Send.Player)

		cli, err = parseCLI(t, prefix, "step", "--ticks", "5", "--url", "http://localhost:6001", "--shards", "game")
		require.NoError(t, err)
		assert.False(t, cli.Debug.Step.Docker)
		assert.Equal(t, []string{"game"}, cli.Debug.Step.Instances)
		assert.Equal(t, "http://localhost:6001", cli.Debug.Step.URL)
	}
}

func TestInvalidLiveOptionsFailBeforeConnecting(t *testing.T) {
	t.Parallel()

	for _, args := range [][]string{
		{"step", "0"}, {"step", "-1"}, {"step", "4294967296"}, {"step", "2", "--ticks", "5"},
		{"reset", "--instance="}, {"reset", "--docker", "--instance", " "}, {"debug", "reset", "--shards="},
		{"state", "--docker", "--url", "http://localhost:5001"}, {"pause", "--url="},
		{"resume", "--instance", "game", "--local"}, {"step", "--instance", "game", "--url", "http://localhost:5001"},
		{"send", "Collect", "--player="}, {"send", "Collect", "--api="},
		{"replay", "--local", "--docker"}, {"replay", "--docker", "--journal", "data"},
	} {
		_, err := parseCLI(t, args...)
		require.Error(t, err, "accepted %q", args)
	}
}
