package schedule

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/cli/internal/clierr"
	"github.com/argus-labs/world-engine/cli/internal/shardbin"
	"github.com/argus-labs/world-engine/cli/internal/shardtest"
)

// staged is the schedule of a shard with stages, as its binary prints it.
const staged = `{
  "tick_rate": 30,
  "stages": ["input", "update"],
  "init": [],
  "systems": [
    {
      "name": "arena.Steer", "module": "arena", "stage": "input", "wave": 0,
      "reads": ["arena.Pilot"], "writes": ["arena.Velocity"], "sends": [], "receives": [],
      "commands": ["arena.Turn"], "emits": [], "pushes": ["arena.Shot"], "drains": [], "posts": [],
      "resources": [], "entities": false, "reset": false
    },
    {
      "name": "arena.Move", "module": "arena", "stage": "update", "wave": 1,
      "reads": ["arena.Velocity"], "writes": ["arena.Position"], "sends": [], "receives": [],
      "commands": [], "emits": [], "pushes": [], "drains": ["arena.Shot"], "posts": ["arena.Score"],
      "resources": ["arena.Grid"], "entities": false, "reset": true
    }
  ],
  "a_field_of_a_later_host": true
}
`

// canned is a shard binary that prints what a test says, and remembers how it was run.
type canned struct {
	stdout, stderr string
	err            error

	target shardbin.Target
	mode   string
	args   []string
}

func (c *canned) run(
	_ context.Context, target shardbin.Target, stdout, stderr io.Writer, mode string, args ...string,
) error {
	c.target, c.mode, c.args = target, mode, args

	_, _ = io.WriteString(stdout, c.stdout)
	_, _ = io.WriteString(stderr, c.stderr)

	return c.err
}

func TestScheduleTable(t *testing.T) {
	t.Parallel()

	binary := &canned{stdout: staged}
	cmd := &Cmd{Shard: "./shards/arena", Dir: t.TempDir(), run: binary.run}

	var out bytes.Buffer
	require.NoError(t, cmd.schedule(t.Context(), &out))

	assert.Equal(t, shardbin.Target{Dir: cmd.Dir, Package: "./shards/arena"}, binary.target)
	assert.Equal(t, "schedule", binary.mode)
	assert.Equal(t, []string{"--json"}, binary.args)

	assert.Equal(t, `Schedule of ./shards/arena

Tick rate: 30 ticks a second
Stages:    input → update

Init systems (run once, before the first tick)
  none

Tick systems (in the order they run)
  #  STAGE   WAVE  SYSTEM       READS           WRITES          ALSO
  0  input   0     arena.Steer  arena.Pilot     arena.Velocity  commands arena.Turn; pushes arena.Shot
  1  update  1     arena.Move   arena.Velocity  arena.Position  drains arena.Shot; posts arena.Score; resources arena.Grid; can reset the run
`, out.String())
}

// TestScheduleJSONIsTheBinarysDocument: with --json the output is what the shard's binary
// printed, whole, fields this CLI does not know included.
func TestScheduleJSONIsTheBinarysDocument(t *testing.T) {
	t.Parallel()

	cmd := &Cmd{Shard: "./shards/arena", JSON: true, Dir: t.TempDir(), run: (&canned{stdout: staged}).run}

	var out bytes.Buffer
	require.NoError(t, cmd.schedule(t.Context(), &out))
	//nolint:testifylint // verifies byte-for-byte passthrough, not just JSON equivalence
	assert.Equal(t, staged, out.String())
}

func TestScheduleThatCouldNotRunExitsWithUsage(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		shard  string
		binary canned
		want   string
	}{
		{
			name:  "the shard does not build",
			shard: "./shards/arena",
			binary: canned{
				stderr: "./main.go:9:2: undefined: nope\n", err: errors.New("go run: exit status 1"),
			},
			want: "./main.go:9:2: undefined: nope",
		},
		{
			name:  "the host refuses the manifest",
			shard: "./shards/arena",
			binary: canned{
				stderr: "wire: the schema does not match world.lock: run `world gen`\nexit status 2\n",
				err:    errors.New("go run: exit status 1"),
			},
			want: "the schema does not match world.lock",
		},
		{
			name:   "a binary that is not a World host",
			shard:  "./shards/arena",
			binary: canned{stdout: "hello\n"},
			want:   "printed no schedule",
		},
		{
			name:   "a shard the project does not have",
			shard:  "arena",
			binary: canned{stdout: staged},
			want:   "world.toml",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			cmd := &Cmd{Shard: tt.shard, Dir: t.TempDir(), run: tt.binary.run}

			var out bytes.Buffer

			err := cmd.schedule(t.Context(), &out)
			require.ErrorContains(t, err, tt.want)
			assert.Equal(t, clierr.ExitUsage, clierr.ExitCode(err))
			assert.NotContains(t, err.Error(), "exit status")
			assert.Empty(t, out.String())
		})
	}
}

// TestScheduleOfTheTemplate runs the real thing: the basic template's own binary, built and
// run by the go command, states its schedule.
func TestScheduleOfTheTemplate(t *testing.T) {
	t.Parallel()

	var out bytes.Buffer

	asJSON := &Cmd{JSON: true, Dir: shardtest.TemplateDir(t)}
	require.NoError(t, asJSON.schedule(t.Context(), &out), out.String())

	var got Schedule
	require.NoError(t, json.Unmarshal(out.Bytes(), &got))

	assert.Positive(t, got.TickRate)
	assert.Empty(t, got.Stages)

	require.Len(t, got.Init, 1)
	assert.Equal(t, "game.SpawnDefaultPlayers", got.Init[0].Name)
	assert.Equal(t, []string{"game.PlayerTag", "game.Health"}, got.Init[0].Writes)
	assert.True(t, got.Init[0].Entities)

	order := make([]string, 0, len(got.Systems))
	for _, sys := range got.Systems {
		order = append(order, sys.Name)
	}

	assert.Equal(t, []string{
		"game.TrackSessions", "game.CreatePlayerSystem", "game.RegenSystem", "game.AttackPlayerSystem",
		"game.GraveyardSystem",
	}, order)

	attack := got.Systems[3]
	assert.Equal(t, "game", attack.Module)
	assert.Equal(t, []string{"game.PlayerTag"}, attack.Reads)
	assert.Equal(t, []string{"game.Health"}, attack.Writes)
	assert.Equal(t, []string{"game.AttackPlayer"}, attack.Commands)
	assert.Equal(t, []string{"game.PlayerDeath"}, attack.Emits)
	assert.Equal(t, []string{"game.PlayerDied"}, attack.Sends)
	assert.Equal(t, []string{"session.Connected", "session.Disconnected", "session.Started"}, got.Systems[0].Receives)

	// The table, for the same shard named by its ID.
	out.Reset()

	table := &Cmd{Shard: "game", Dir: shardtest.TemplateDir(t)}
	require.NoError(t, table.schedule(t.Context(), &out))

	assert.Contains(t, out.String(), "Schedule of ./server\n")
	assert.Contains(t, out.String(), "Stages:    none declared")
	assert.Regexp(
		t,
		`(?m)^  0  -\s+0\s+game\.SpawnDefaultPlayers\s+-\s+game\.PlayerTag, game\.Health\s+spawns or destroys entities$`,
		out.String(),
	)
	assert.Regexp(
		t,
		`(?m)^  3  -\s+3\s+game\.AttackPlayerSystem\s+game\.PlayerTag\s+game\.Health\s+sends game\.PlayerDied; `+
			`commands game\.AttackPlayer; emits game\.PlayerDeath; spawns or destroys entities$`,
		out.String(),
	)
}

func TestScheduleCanceledExitsWithInterrupted(t *testing.T) {
	t.Parallel()

	t.Run("runner returns error after cancel", func(t *testing.T) {
		t.Parallel()

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		cmd := &Cmd{
			Shard: "./shards/arena",
			Dir:   t.TempDir(),
			run: func(_ context.Context, _ shardbin.Target, _, stderr io.Writer, _ string, _ ...string) error {
				cancel()

				_, _ = io.WriteString(stderr, "signal: killed\n")

				return errors.New("go run: signal: killed")
			},
		}

		var out bytes.Buffer

		err := cmd.schedule(ctx, &out)
		require.ErrorIs(t, err, context.Canceled)
		assert.Equal(t, clierr.ExitInterrupted, clierr.ExitCode(err))
		assert.False(t, clierr.ShouldPrint(err))
		assert.Empty(t, out.String())
	})

	t.Run("runner returns valid JSON after cancel", func(t *testing.T) {
		t.Parallel()

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		cmd := &Cmd{
			Shard: "./shards/arena",
			Dir:   t.TempDir(),
			run: func(_ context.Context, _ shardbin.Target, stdout, _ io.Writer, _ string, _ ...string) error {
				cancel()

				_, _ = io.WriteString(stdout, staged)

				return nil
			},
		}

		var out bytes.Buffer

		err := cmd.schedule(ctx, &out)
		require.ErrorIs(t, err, context.Canceled)
		assert.Equal(t, clierr.ExitInterrupted, clierr.ExitCode(err))
		assert.False(t, clierr.ShouldPrint(err))
		assert.Empty(t, out.String())
	})
}
