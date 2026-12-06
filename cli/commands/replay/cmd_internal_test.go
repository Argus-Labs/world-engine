package replay

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	pkgerrors "github.com/argus-labs/world-engine/cli/internal/errors"
	"github.com/argus-labs/world-engine/cli/internal/shardbin"
	"github.com/argus-labs/world-engine/cli/internal/shardtest"
)

const (
	okOutput = "tick=1 digest=00000000000000aa\ntick=2 digest=00000000000000bb\n" +
		"replay ok journal=/j from=1 to=2 ticks=2 digest=00000000000000bb\n"
	divergedOutput = "tick=5 digest=0000000000000005\ntick=6 digest=0000000000000006\ntick=7 digest=00000000000000ff\n" +
		`divergence tick=7 want=0000000000000007 got=00000000000000ff reason="the state after the tick differs"` + "\n" +
		"replay diverged journal=/j from=5 to=9 ticks=2 first_divergence=7\n"
)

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

// command returns a replay of a journal by a canned binary, in a directory with no world.toml:
// the shard is named as a package.
func command(t *testing.T, binary *canned) *Cmd {
	t.Helper()

	return &Cmd{Shard: "./shards/game", Journal: "/j", Dir: t.TempDir(), run: binary.run}
}

func TestParse(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		output string
		want   *Result
		ticks  int
	}{
		{
			name:   "every tick reproduced",
			output: okOutput,
			want:   &Result{Journal: "/j", From: 1, To: 2, Ticks: 2, Digest: "00000000000000bb"},
			ticks:  2,
		},
		{
			name:   "nothing to replay",
			output: "replay ok journal=/var/lib/a journal ticks=0\n",
			want:   &Result{Journal: "/var/lib/a journal"},
		},
		{
			name:   "a divergence",
			output: divergedOutput,
			want: &Result{
				Journal: "/j", From: 5, To: 9, Ticks: 2, Diverged: true,
				Divergence: &Divergence{
					Tick:   7,
					Want:   "0000000000000007",
					Got:    "00000000000000ff",
					Reason: "the state after the tick differs",
				},
			},
			ticks: 3,
		},
		{
			name: "a reason that quotes, in a journal whose path has spaces and an equals sign",
			output: `divergence tick=3 want=0000000000000001 got=0000000000000002 reason="the tick aborted: panic: \"boom\" to=9"` +
				"\nreplay diverged journal=/a b/from=1 to=2 from=3 to=4 ticks=0 first_divergence=3\n",
			want: &Result{
				Journal: "/a b/from=1 to=2", From: 3, To: 4, Diverged: true,
				Divergence: &Divergence{
					Tick: 3, Want: "0000000000000001", Got: "0000000000000002",
					Reason: `the tick aborted: panic: "boom" to=9`,
				},
			},
		},
		{
			name:   "a verdict with no line for the tick still names it",
			output: "replay diverged journal=/j from=1 to=4 ticks=1 first_divergence=2\n",
			want: &Result{
				Journal: "/j", From: 1, To: 4, Ticks: 1, Diverged: true, Divergence: &Divergence{Tick: 2},
			},
		},
		{
			name:   "what a game prints is not the replay's",
			output: "spawning players\ntick=1 digest=00000000000000aa\nreplay ok maybe\n" + okOutput,
			want:   &Result{Journal: "/j", From: 1, To: 2, Ticks: 2, Digest: "00000000000000bb"},
			ticks:  3,
		},
		{
			name:   "no verdict",
			output: "tick=1 digest=00000000000000aa\n",
			ticks:  1,
		},
		{name: "nothing"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			var seen []uint64

			got, err := parse(strings.NewReader(tt.output), func(_ uint64, digest string, count uint64) {
				assert.Len(t, digest, 16)

				seen = append(seen, count)
			})
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)

			// The ticks are counted as they come.
			require.Len(t, seen, tt.ticks)

			for i, count := range seen {
				assert.Equal(t, uint64(i+1), count)
			}
		})
	}
}

func TestParseRefusesALineTooLongToHold(t *testing.T) {
	t.Parallel()

	_, err := parse(strings.NewReader(strings.Repeat("x", scanLimit+1)), func(uint64, string, uint64) {})
	require.ErrorContains(t, err, "read the replay's output")
}

// TestReplayRunsTheShardsReplayMode: the command runs the replay mode of the shard's binary in
// the project, on the journal as an absolute path, with the range it was given.
func TestReplayRunsTheShardsReplayMode(t *testing.T) {
	t.Parallel()

	binary := &canned{stdout: okOutput}
	cmd := command(t, binary)
	cmd.Journal = "relative/journal"
	cmd.From, cmd.To = 40, 90

	var out bytes.Buffer
	require.NoError(t, cmd.replay(t.Context(), &out))

	journal, err := filepath.Abs("relative/journal")
	require.NoError(t, err)

	assert.Equal(t, shardbin.Target{Dir: cmd.Dir, Package: "./shards/game"}, binary.target)
	assert.Equal(t, "replay", binary.mode)
	assert.Equal(t, []string{"--journal", journal, "--digests", "--from", "40", "--to", "90"}, binary.args)

	// With no range, the binary picks it: everything the journal can replay.
	whole := command(t, binary)
	require.NoError(t, whole.replay(t.Context(), io.Discard))
	assert.Equal(t, []string{"--journal", "/j", "--digests"}, binary.args)
}

func TestReplayReportsAReplayThatReproduced(t *testing.T) {
	t.Parallel()

	var out bytes.Buffer

	cmd := command(t, &canned{stdout: okOutput})
	require.NoError(t, cmd.replay(t.Context(), &out))

	assert.Equal(t, "Replaying /j on ./shards/game\n"+
		"✔ Replay reproduced 2 ticks (1 to 2), final digest 00000000000000bb\n", out.String())
}

func TestReplayReportsAJournalWithNothingToReplay(t *testing.T) {
	t.Parallel()

	var out bytes.Buffer

	cmd := command(t, &canned{stdout: "replay ok journal=/j ticks=0\n"})
	require.NoError(t, cmd.replay(t.Context(), &out))

	assert.Contains(t, out.String(), "✔ Nothing to replay")
}

// TestReplayReportsTheFirstDivergingTick: a replay that diverged prints the tick, and the command
// fails with exit status 1 and nothing more for main to print. The binary's own exit status is
// the go command's, and says nothing.
func TestReplayReportsTheFirstDivergingTick(t *testing.T) {
	t.Parallel()

	var out bytes.Buffer

	cmd := command(t, &canned{
		stdout: divergedOutput, stderr: "exit status 1\n", err: errors.New("go run: exit status 1"),
	})

	err := cmd.replay(t.Context(), &out)
	require.ErrorIs(t, err, ErrDiverged)
	require.ErrorContains(t, err, "at tick 7")
	assert.Equal(t, pkgerrors.ExitFailed, pkgerrors.ExitCode(err))
	assert.True(t, pkgerrors.IsSilent(err), "the report is printed already")

	assert.Contains(t, out.String(), "✖ Replay diverged at tick 7: the state after the tick differs\n")
	assert.Contains(
		t,
		out.String(),
		"the journal records digest 0000000000000007, the replay computed 00000000000000ff\n",
	)
	assert.Contains(t, out.String(), "2 ticks reproduced before it (ticks 5 to 9 were asked for)\n")
}

// TestReplayThatCouldNotRunExitsWithUsage: a binary that printed no verdict did not replay, and
// what it wrote to standard error says why.
func TestReplayThatCouldNotRunExitsWithUsage(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		binary canned
		want   string
	}{
		{
			name: "the shard does not build",
			binary: canned{
				stderr: "# example.com/game/shards/game\n./main.go:9:2: undefined: nope\n",
				err:    errors.New("go run: exit status 1"),
			},
			want: "./main.go:9:2: undefined: nope",
		},
		{
			name: "the journal is in use",
			binary: canned{
				stdout: "",
				stderr: "replay: host: the journal directory is in use by another host (/j)\nexit status 2\n",
				err:    errors.New("go run: exit status 1"),
			},
			want: "the journal directory is in use by another host (/j)",
		},
		{
			name:   "the go command cannot be run",
			binary: canned{err: errors.New(`exec: "go": executable file not found in $PATH`)},
			want:   "executable file not found",
		},
		{
			name:   "a binary that is not a Cardinal host",
			binary: canned{stdout: "hello\n"},
			want:   "printed no result",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			var out bytes.Buffer

			err := command(t, &tt.binary).replay(t.Context(), &out)
			require.ErrorContains(t, err, tt.want)
			assert.Equal(t, pkgerrors.ExitUsage, pkgerrors.ExitCode(err))
			assert.NotErrorIs(t, err, ErrDiverged)
			assert.False(t, pkgerrors.IsSilent(err), "main prints why")
			assert.NotContains(t, err.Error(), "exit status", "the go command's own line is noise")
		})
	}
}

func TestReplayOfAnUnknownShardExitsWithUsage(t *testing.T) {
	t.Parallel()

	cmd := command(t, &canned{stdout: okOutput})
	cmd.Shard = "game"

	err := cmd.replay(t.Context(), io.Discard)
	require.ErrorContains(t, err, "world.toml")
	assert.Equal(t, pkgerrors.ExitUsage, pkgerrors.ExitCode(err))
}

// TestReplayShowsProgress: a long replay prints where it is every progressEvery ticks, and with
// --digests every tick's digest instead.
func TestReplayShowsProgress(t *testing.T) {
	t.Parallel()

	var long strings.Builder

	const ticks = 2*progressEvery + 500
	for tick := 1; tick <= ticks; tick++ {
		fmt.Fprintf(&long, "tick=%d digest=%016x\n", tick+100, tick)
	}

	fmt.Fprintf(&long, "replay ok journal=/j from=101 to=%d ticks=%d digest=%016x\n", ticks+100, ticks, ticks)

	var out bytes.Buffer

	cmd := command(t, &canned{stdout: long.String()})
	require.NoError(t, cmd.replay(t.Context(), &out))

	assert.Equal(t, "Replaying /j on ./shards/game\n"+
		"  replayed 1000 ticks, through tick 1100\n"+
		"  replayed 2000 ticks, through tick 2100\n"+
		"✔ Replay reproduced 2500 ticks (101 to 2600), final digest 00000000000009c4\n", out.String())

	out.Reset()

	digests := command(t, &canned{stdout: okOutput})
	digests.Digests = true
	require.NoError(t, digests.replay(t.Context(), &out))

	assert.Equal(t, "Replaying /j on ./shards/game\n"+
		"tick=1 digest=00000000000000aa\ntick=2 digest=00000000000000bb\n"+
		"✔ Replay reproduced 2 ticks (1 to 2), final digest 00000000000000bb\n", out.String())
}

// TestReplayJSON: with --json the output is one document and nothing else, also for a replay
// that diverged, which still fails with exit status 1.
func TestReplayJSON(t *testing.T) {
	t.Parallel()

	var out bytes.Buffer

	ok := command(t, &canned{stdout: okOutput})
	ok.JSON = true
	require.NoError(t, ok.replay(t.Context(), &out))

	var got Result
	require.NoError(t, json.Unmarshal(out.Bytes(), &got))
	assert.Equal(t, Result{Journal: "/j", From: 1, To: 2, Ticks: 2, Digest: "00000000000000bb"}, got)

	out.Reset()

	diverged := command(t, &canned{stdout: divergedOutput, err: errors.New("go run: exit status 1")})
	diverged.JSON = true

	err := diverged.replay(t.Context(), &out)
	require.ErrorIs(t, err, ErrDiverged)
	assert.Equal(t, pkgerrors.ExitFailed, pkgerrors.ExitCode(err))

	var document map[string]any
	require.NoError(t, json.Unmarshal(out.Bytes(), &document))
	assert.Equal(t, true, document["diverged"])
	assert.Equal(t, map[string]any{
		"tick": float64(7), "want": "0000000000000007", "got": "00000000000000ff",
		"reason": "the state after the tick differs",
	}, document["divergence"])
	assert.NotContains(t, document, "digest")
}

// TestReplayOfTheTemplatesJournal runs the real thing: a shard of the next-basic template writes
// a journal, and `world replay` reproduces it on the template's own binary, built and run by the
// go command. Not parallel: it sets the tick rate the binary reads from the environment.
func TestReplayOfTheTemplatesJournal(t *testing.T) {
	t.Setenv("CARDINAL_TICK_RATE", strconv.Itoa(shardtest.TickRate))

	shard := shardtest.Start(t, shardtest.Options{})
	at := shard.WaitForTick(120)
	shard.Stop()

	var out bytes.Buffer

	cmd := &Cmd{Dir: shardtest.TemplateDir(t), Journal: shard.JournalDir, JSON: true}
	require.NoError(t, cmd.replay(t.Context(), &out), out.String())

	var got Result
	require.NoError(t, json.Unmarshal(out.Bytes(), &got))

	assert.False(t, got.Diverged)
	assert.Equal(t, uint64(1), got.From)
	assert.GreaterOrEqual(t, got.To, at)
	assert.Equal(t, got.To, got.Ticks, "every tick from the first was replayed")
	assert.Len(t, got.Digest, 16)

	// A part of it, by the shard's ID in world.toml.
	out.Reset()

	part := &Cmd{Shard: "game", Dir: shardtest.TemplateDir(t), Journal: shard.JournalDir, From: 50, To: 99}
	require.NoError(t, part.replay(t.Context(), &out), out.String())
	assert.Contains(t, out.String(), "✔ Replay reproduced 50 ticks (50 to 99), final digest ")

	// A range the journal does not hold could not be replayed, which is not a divergence.
	past := &Cmd{Dir: shardtest.TemplateDir(t), Journal: shard.JournalDir, From: 1, To: got.To + 1000}

	err := past.replay(t.Context(), io.Discard)
	require.Error(t, err)
	require.NotErrorIs(t, err, ErrDiverged)
	assert.Equal(t, pkgerrors.ExitUsage, pkgerrors.ExitCode(err))
}
