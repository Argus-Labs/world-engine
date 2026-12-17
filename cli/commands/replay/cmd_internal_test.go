package replay

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/cli/internal/clierr"
	"github.com/argus-labs/world-engine/cli/internal/docker"
	"github.com/argus-labs/world-engine/cli/internal/shardbin"
	"github.com/argus-labs/world-engine/cli/internal/shardtest"
)

const (
	okOutput = "tick=1 digest=00000000000000aa\ntick=2 digest=00000000000000bb\n" +
		"replay ok journal=/j from=1 to=2 ticks=2 verified=2 reconstructed=0 unverified=0 digest=00000000000000bb\n"
	divergedOutput = "tick=5 digest=0000000000000005\ntick=6 digest=0000000000000006\ntick=7 digest=00000000000000ff\n" +
		`divergence tick=7 want=0000000000000007 got=00000000000000ff reason="the state after the tick differs"` + "\n" +
		"replay diverged journal=/j from=5 to=9 ticks=2 verified=2 reconstructed=0 unverified=0 first_divergence=7\n"
	// unverifiedOutput is a replay of a journal that another build wrote up to tick 3, and whose
	// last tick, 4, has no outcome: the process that wrote it was killed in it.
	unverifiedOutput = "tick=1 digest=00000000000000aa\ntick=2 digest=00000000000000bb\n" +
		"tick=3 digest=00000000000000cc\ntick=4 digest=00000000000000dd\n" +
		`open tail tick=4 reason="the journal ends before the tick's outcome"` + "\n" +
		"replay unverified journal=/j from=1 to=4 ticks=4 verified=0 reconstructed=1 unverified=3 " +
		"digest=00000000000000dd\n"
	// abortedTail is the reason of an open tail that aborted in the replay, as the host names it.
	abortedTail = "journal: the log's last tick aborts, and the log ends before saying how the tick ended: " +
		"tick 4: trapped"
	// abortedTailOutput is a replay whose range ends at the journal's last tick, 4, which has no
	// outcome and aborts in the replay: the range ends at tick 3, every tick of which was verified.
	abortedTailOutput = "tick=1 digest=00000000000000aa\ntick=2 digest=00000000000000bb\n" +
		"tick=3 digest=00000000000000cc\n" +
		`open tail tick=4 reason="` + abortedTail + `"` + "\n" +
		"replay unverified journal=/j from=1 to=3 ticks=3 verified=3 reconstructed=0 unverified=0 " +
		"digest=00000000000000cc\n"
	// onlyAbortedTailOutput is a replay whose range holds the aborted tail alone.
	onlyAbortedTailOutput = `open tail tick=4 reason="` + abortedTail + `"` + "\n" +
		"replay unverified journal=/j ticks=0\n"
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
			name:   "every tick verified",
			output: okOutput,
			want: &Result{
				Outcome: OutcomeOK, Journal: "/j", From: 1, To: 2, Ticks: 2, Verified: 2, Digest: "00000000000000bb",
			},
			ticks: 2,
		},
		{
			name:   "ticks another build wrote, and an open tail",
			output: unverifiedOutput,
			want: &Result{
				Outcome: OutcomeUnverified, Journal: "/j", From: 1, To: 4, Ticks: 4, Reconstructed: 1, Unverified: 3,
				Digest:   "00000000000000dd",
				OpenTail: &OpenTail{Tick: 4, Reason: "the journal ends before the tick's outcome"},
			},
			ticks: 4,
		},
		{
			name:   "an open tail that aborted ends the range at the tick before it",
			output: abortedTailOutput,
			want: &Result{
				Outcome: OutcomeUnverified, Journal: "/j", From: 1, To: 3, Ticks: 3, Verified: 3,
				Digest: "00000000000000cc", OpenTail: &OpenTail{Tick: 4, Reason: abortedTail},
			},
			ticks: 3,
		},
		{
			name:   "a range whose only tick is an open tail that aborted",
			output: onlyAbortedTailOutput,
			want: &Result{
				Outcome: OutcomeUnverified, Journal: "/j", OpenTail: &OpenTail{Tick: 4, Reason: abortedTail},
			},
		},
		{
			name:   "nothing to replay",
			output: "replay ok journal=/var/lib/a journal ticks=0\n",
			want:   &Result{Outcome: OutcomeOK, Journal: "/var/lib/a journal"},
		},
		{
			name:   "a divergence",
			output: divergedOutput,
			want: &Result{
				Outcome: OutcomeDiverged, Journal: "/j", From: 5, To: 9, Ticks: 2, Verified: 2,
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
				"\nreplay diverged journal=/a b/from=1 to=2 ticks=9 verified=9 from=3 to=4 ticks=0 verified=0 " +
				"reconstructed=0 unverified=0 first_divergence=3\n",
			want: &Result{
				Outcome: OutcomeDiverged, Journal: "/a b/from=1 to=2 ticks=9 verified=9", From: 3, To: 4,
				Divergence: &Divergence{
					Tick: 3, Want: "0000000000000001", Got: "0000000000000002",
					Reason: `the tick aborted: panic: "boom" to=9`,
				},
			},
		},
		{
			name: "a verdict with no line for the tick still names it",
			output: "replay diverged journal=/j from=1 to=4 ticks=1 verified=0 reconstructed=0 unverified=1 " +
				"first_divergence=2\n",
			want: &Result{
				Outcome: OutcomeDiverged, Journal: "/j", From: 1, To: 4, Ticks: 1, Unverified: 1,
				Divergence: &Divergence{Tick: 2},
			},
		},
		{
			name:   "what a game prints is not the replay's",
			output: "spawning players\ntick=1 digest=00000000000000aa\nreplay ok maybe\n" + okOutput,
			want: &Result{
				Outcome: OutcomeOK, Journal: "/j", From: 1, To: 2, Ticks: 2, Verified: 2, Digest: "00000000000000bb",
			},
			ticks: 3,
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

// TestParseRefusesASummaryItDoesNotRead: a binary built on a host that prints another summary,
// such as the older one with no counts, is not taken to have replayed nothing, nor to have
// verified every tick.
func TestParseRefusesASummaryItDoesNotRead(t *testing.T) {
	t.Parallel()

	for _, summary := range []string{
		"replay ok journal=/j from=1 to=2 ticks=2 digest=00000000000000bb",
		"replay diverged journal=/j from=1 to=4 ticks=1 first_divergence=2",
		"replay unverified journal=/j from=1 to=2 ticks=2",
	} {
		_, err := parse(strings.NewReader("tick=1 digest=00000000000000aa\n"+summary+"\n"),
			func(uint64, string, uint64) {})
		require.ErrorContains(t, err, "printed a result this CLI does not read", summary)
		require.ErrorContains(t, err, summary)
	}
}

func TestParseRefusesALineTooLongToHold(t *testing.T) {
	t.Parallel()

	_, err := parse(strings.NewReader(strings.Repeat("x", scanLimit+1)), func(uint64, string, uint64) {})
	require.ErrorContains(t, err, "read the replay's output")
}

func TestReplayDefaultsToTheDevJournal(t *testing.T) {
	t.Setenv("WORLD_JOURNAL_DIR", "")

	binary := &canned{stdout: okOutput}
	cmd := &Cmd{Shard: "game", Dir: worldProject(t), run: binary.run}
	err := cmd.Execute(t.Context(), io.Discard)
	require.ErrorContains(t, err, "world dev")
	require.ErrorContains(t, err, "--docker")
	assert.Empty(t, binary.mode)

	require.NoError(t, os.MkdirAll(filepath.Join(cmd.Dir, "journal", "game"), 0o700))
	require.NoError(t, cmd.Execute(t.Context(), io.Discard))
	assert.Equal(t, []string{"--journal", filepath.Join(cmd.Dir, "journal", "game"), "--digests"}, binary.args)

	// Changing the environment between calls must not reuse an earlier default.
	custom := t.TempDir()
	t.Setenv("WORLD_JOURNAL_DIR", custom)
	require.NoError(t, cmd.Execute(t.Context(), io.Discard))
	assert.Equal(t, []string{"--journal", custom, "--digests"}, binary.args)

	cmd.Journal = t.TempDir()
	require.NoError(t, cmd.Execute(t.Context(), io.Discard))
	assert.Equal(t, []string{"--journal", cmd.Journal, "--digests"}, binary.args)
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

	// --allow-unverified goes through to the binary.
	allowed := command(t, binary)
	allowed.AllowUnverified = true
	require.NoError(t, allowed.replay(t.Context(), io.Discard))
	assert.Equal(t, []string{"--journal", "/j", "--digests", "--allow-unverified"}, binary.args)
}

func TestReplayReportsAReplayThatReproduced(t *testing.T) {
	t.Parallel()

	var out bytes.Buffer

	cmd := command(t, &canned{stdout: okOutput})
	require.NoError(t, cmd.replay(t.Context(), &out))

	assert.Equal(t, "Replaying /j on ./shards/game\n"+
		"✔ Replay verified all 2 ticks (1 to 2), final digest 00000000000000bb\n", out.String())
}

// TestReplayReportsTicksItCouldNotVerify: a replay that diverged nowhere and could not check
// every tick says how many it did not verify and why, and fails with exit status 3 and nothing
// more for main to print, unless --allow-unverified accepts it. The binary's own exit status is
// the go command's, and says nothing.
func TestReplayReportsTicksItCouldNotVerify(t *testing.T) {
	t.Parallel()

	const report = "Replaying /j on ./shards/game\n" +
		"⚠ Replayed, but 4 of 4 ticks were not verified: 3 written by another build, 1 reconstructed " +
		"(ticks 1 to 4), final digest 00000000000000dd\n" +
		"  3 written by another build of the shard: their outcomes are not this build's to check; " +
		"replay the journal on the build that wrote it to verify them\n" +
		"  tick 4 is the journal's open tail: the journal ends before the tick's outcome\n"

	var out bytes.Buffer

	binary := &canned{stdout: unverifiedOutput, stderr: "exit status 3\n", err: errors.New("go run: exit status 1")}

	err := command(t, binary).replay(t.Context(), &out)
	require.ErrorIs(t, err, ErrUnverified)
	require.ErrorContains(t, err, "4 of 4 ticks were not verified: 3 written by another build, 1 reconstructed")
	assert.Equal(t, clierr.ExitUnverified, clierr.ExitCode(err))
	assert.True(t, clierr.IsSilent(err), "the report is printed already")
	assert.Equal(t, report, out.String())

	// Accepted: the same report, and the command succeeds, whatever the binary's status.
	out.Reset()

	allowed := command(t, binary)
	allowed.AllowUnverified = true
	require.NoError(t, allowed.replay(t.Context(), &out))
	assert.Equal(t, report, out.String())

	// --allow-unverified accepts what could not be checked, never a divergence.
	diverged := command(t, &canned{stdout: divergedOutput, err: errors.New("go run: exit status 1")})
	diverged.AllowUnverified = true
	require.ErrorIs(t, diverged.replay(t.Context(), io.Discard), ErrDiverged)
}

// TestReplayReportsAnOpenTailThatAborted: a journal whose last tick has no outcome, and aborts in
// the replay, is unverified whatever the ticks before it were: the replay says that the tick could
// not be checked and why, and fails with exit status 3, unless --allow-unverified accepts it. So
// it is when the range holds that tick alone.
func TestReplayReportsAnOpenTailThatAborted(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name, output, report string
	}{
		{
			name:   "after ticks that were verified",
			output: abortedTailOutput,
			report: "⚠ Replayed, but the journal's last tick, 4, aborted and the journal does not say how it " +
				"ended (ticks 1 to 3), final digest 00000000000000cc\n" +
				"  tick 4 is the journal's open tail: " + abortedTail + "\n",
		},
		{
			name:   "alone in the range",
			output: onlyAbortedTailOutput,
			report: "⚠ Replayed nothing that could be checked: the journal's last tick, 4, aborted and the " +
				"journal does not say how it ended\n" +
				"  tick 4 is the journal's open tail: " + abortedTail + "\n",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			binary := &canned{stdout: tt.output, stderr: "exit status 3\n", err: errors.New("go run: exit status 1")}

			var out bytes.Buffer

			err := command(t, binary).replay(t.Context(), &out)
			require.ErrorIs(t, err, ErrUnverified)
			require.ErrorContains(t, err, "the journal's last tick, 4, aborted")
			assert.NotContains(t, err.Error(), "0 of", "no count is blamed for the tail")
			assert.Equal(t, clierr.ExitUnverified, clierr.ExitCode(err))
			assert.Equal(t, "Replaying /j on ./shards/game\n"+tt.report, out.String())

			allowed := command(t, binary)
			allowed.AllowUnverified = true
			require.NoError(t, allowed.replay(t.Context(), io.Discard))

			// The JSON carries the tail past the range's last tick.
			asJSON := command(t, binary)
			asJSON.JSON = true

			out.Reset()
			require.ErrorIs(t, asJSON.replay(t.Context(), &out), ErrUnverified)

			var got Result
			require.NoError(t, json.Unmarshal(out.Bytes(), &got))
			assert.Equal(t, OutcomeUnverified, got.Outcome)
			require.NotNil(t, got.OpenTail)
			assert.Equal(t, OpenTail{Tick: 4, Reason: abortedTail}, *got.OpenTail)
			assert.Greater(t, got.OpenTail.Tick, got.To)
		})
	}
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
	assert.Equal(t, clierr.ExitFailed, clierr.ExitCode(err))
	assert.True(t, clierr.IsSilent(err), "the report is printed already")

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
			name:   "a binary that is not a World host",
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
			assert.Equal(t, clierr.ExitUsage, clierr.ExitCode(err))
			require.NotErrorIs(t, err, ErrDiverged)
			assert.False(t, clierr.IsSilent(err), "main prints why")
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
	assert.Equal(t, clierr.ExitUsage, clierr.ExitCode(err))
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

	fmt.Fprintf(
		&long,
		"replay ok journal=/j from=101 to=%d ticks=%d verified=%d reconstructed=0 unverified=0 digest=%016x\n",
		ticks+100,
		ticks,
		ticks,
		ticks,
	)

	var out bytes.Buffer

	cmd := command(t, &canned{stdout: long.String()})
	require.NoError(t, cmd.replay(t.Context(), &out))

	assert.Equal(t, "Replaying /j on ./shards/game\n"+
		"  replayed 1000 ticks, through tick 1100\n"+
		"  replayed 2000 ticks, through tick 2100\n"+
		"✔ Replay verified all 2500 ticks (101 to 2600), final digest 00000000000009c4\n", out.String())

	out.Reset()

	digests := command(t, &canned{stdout: okOutput})
	digests.Digests = true
	require.NoError(t, digests.replay(t.Context(), &out))

	assert.Equal(t, "Replaying /j on ./shards/game\n"+
		"tick=1 digest=00000000000000aa\ntick=2 digest=00000000000000bb\n"+
		"✔ Replay verified all 2 ticks (1 to 2), final digest 00000000000000bb\n", out.String())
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
	assert.Equal(t, Result{
		Outcome: OutcomeOK, Journal: "/j", From: 1, To: 2, Ticks: 2, Verified: 2, Digest: "00000000000000bb",
	}, got)

	out.Reset()

	unverified := command(t, &canned{stdout: unverifiedOutput, err: errors.New("go run: exit status 1")})
	unverified.JSON = true

	err := unverified.replay(t.Context(), &out)
	require.ErrorIs(t, err, ErrUnverified)
	assert.Equal(t, clierr.ExitUnverified, clierr.ExitCode(err))

	var counted map[string]any
	require.NoError(t, json.Unmarshal(out.Bytes(), &counted))
	assert.Equal(t, "unverified", counted["outcome"])
	assert.Equal(t, []any{float64(4), float64(0), float64(1), float64(3)},
		[]any{counted["ticks"], counted["verified"], counted["reconstructed"], counted["unverified"]})
	assert.Equal(t, map[string]any{
		"tick": float64(4), "reason": "the journal ends before the tick's outcome",
	}, counted["open_tail"])

	out.Reset()

	diverged := command(t, &canned{stdout: divergedOutput, err: errors.New("go run: exit status 1")})
	diverged.JSON = true

	err = diverged.replay(t.Context(), &out)
	require.ErrorIs(t, err, ErrDiverged)
	assert.Equal(t, clierr.ExitFailed, clierr.ExitCode(err))

	var document map[string]any
	require.NoError(t, json.Unmarshal(out.Bytes(), &document))
	assert.Equal(t, "diverged", document["outcome"])
	assert.Equal(t, map[string]any{
		"tick": float64(7), "want": "0000000000000007", "got": "00000000000000ff",
		"reason": "the state after the tick differs",
	}, document["divergence"])
	assert.NotContains(t, document, "digest")
}

func TestReplayJSONDigestsIncludeTheDivergingTick(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name   string
		output string
		err    error
		first  uint64
		last   string
		length int
	}{
		{"verified", okOutput, nil, 1, "00000000000000bb", 2},
		{"diverged", divergedOutput, ErrDiverged, 5, "00000000000000ff", 3},
		{"unverified", unverifiedOutput, ErrUnverified, 1, "00000000000000dd", 4},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			var out bytes.Buffer

			cmd := command(t, &canned{stdout: tc.output})
			cmd.JSON, cmd.Digests = true, true
			require.ErrorIs(t, cmd.replay(t.Context(), &out), tc.err)

			var result Result
			require.NoError(t, json.Unmarshal(out.Bytes(), &result))
			require.Len(t, result.Digests, tc.length)

			tick := tc.first
			for _, entry := range result.Digests {
				assert.Equal(t, tick, entry.Tick)
				tick++
			}

			assert.Equal(t, tc.last, result.Digests[tc.length-1].Digest)
		})
	}
}

// worldOf is the Docker side of a project's world: the journal it keeps for each stopped
// instance, and a shard image that prints what a test says. It remembers what it was asked.
type worldOf struct {
	journals     map[string]docker.ShardJournal
	running      map[string]bool
	journalErrFn func() error
	stdout       string
	err          error

	asked  []string
	ran    docker.ShardJournal
	mode   string
	args   []string
	closed bool
}

func (w *worldOf) open() (worldJournals, error) { return w, nil }

func (w *worldOf) ShardJournal(_ context.Context, project, instance string) (docker.ShardJournal, error) {
	w.asked = append(w.asked, project+"/"+instance)

	if w.journalErrFn != nil {
		return docker.ShardJournal{}, w.journalErrFn()
	}

	if w.running[instance] {
		return docker.ShardJournal{}, fmt.Errorf("container %s: %w", instance, docker.ErrShardRunning)
	}

	j, ok := w.journals[instance]
	if !ok {
		return docker.ShardJournal{}, fmt.Errorf("container %s: %w", instance, docker.ErrNoShardContainer)
	}

	return j, nil
}

func (w *worldOf) RunShardMode(
	_ context.Context, j docker.ShardJournal, stdout, _ io.Writer, mode string, args ...string,
) error {
	w.ran, w.mode, w.args = j, mode, args
	_, _ = io.WriteString(stdout, w.stdout)

	return w.err
}

func (w *worldOf) Close() error {
	w.closed = true

	return nil
}

// worldProject writes a project whose world.toml declares a shard game and a pool lobby of two.
func worldProject(t *testing.T) string {
	t.Helper()

	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "world.toml"), []byte(`organization = "org"
project = "demo"

[[shards]]
id = "game"

[[shards]]
id = "lobby"
pool_size = 2
`), 0o600))

	return dir
}

func journalOf(instance string) docker.ShardJournal {
	return docker.ShardJournal{
		Project: "demo", Instance: instance, Container: "demo-" + instance + "-shard",
		Volume: "demo-" + instance + "-shard-journal", Image: "sha256:0123456789abcdef0123",
		ImageName: "demo-game:latest", Env: []string{"WORLD_PROJECT=demo"},
	}
}

// failingBinary is a go command that fails the test if it is run: a journal of `world start` is
// replayed on the shard's image, never on a binary built here.
func failingBinary(t *testing.T) shardbin.Runner {
	t.Helper()

	return func(context.Context, shardbin.Target, io.Writer, io.Writer, string, ...string) error {
		t.Error("the shard was built here")

		return errors.New("built here")
	}
}

// TestReplayOfAWorldStartJournalRunsTheShardsImage: with --docker, a shard of world.toml is
// replayed on the journal `world start` keeps for it, on the image that last ran on it, which
// verifies what that build wrote.
func TestReplayOfAWorldStartJournalRunsTheShardsImage(t *testing.T) {
	t.Parallel()

	world := &worldOf{journals: map[string]docker.ShardJournal{"game": journalOf("game")}, stdout: okOutput}
	cmd := &Cmd{Docker: true, Shard: "game", Dir: worldProject(t), From: 40, run: failingBinary(t), world: world.open}

	var out bytes.Buffer
	require.NoError(t, cmd.replay(t.Context(), &out))

	assert.Equal(t, []string{"demo/game"}, world.asked)
	assert.Equal(t, journalOf("game"), world.ran)
	assert.Equal(t, "replay", world.mode)
	assert.Equal(t, []string{"--journal", "/journal", "--digests", "--from", "40"}, world.args)
	assert.True(t, world.closed)

	assert.Equal(t, "Replaying the journal of game (volume demo-game-shard-journal) on its image "+
		"demo-game:latest (0123456789ab)\n"+
		"✔ Replay verified all 2 ticks (1 to 2), final digest 00000000000000bb\n", out.String())

	// The JSON result names the volume.
	pool := &worldOf{journals: map[string]docker.ShardJournal{"lobby-2": journalOf("lobby-2")}, stdout: okOutput}
	asJSON := &Cmd{Docker: true, Shard: "lobby-2", Dir: cmd.Dir, JSON: true, run: failingBinary(t), world: pool.open}

	out.Reset()
	require.NoError(t, asJSON.replay(t.Context(), &out))
	assert.Equal(t, []string{"demo/lobby-2"}, pool.asked, "an instance of a pool, by its instance ID")

	var got Result
	require.NoError(t, json.Unmarshal(out.Bytes(), &got))
	assert.Equal(t, "demo-lobby-2-shard-journal", got.Volume)
	assert.Equal(t, "/j", got.Journal, "the directory the shard printed")
}

// TestReplayOfAWorldStartJournalItCannotReplay: a running shard, a shard `world start` never ran
// and a shard named as a package without a journal are refused, each with what to do.
func TestReplayOfAWorldStartJournalItCannotReplay(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name  string
		shard string
		want  string
	}{
		{name: "running", shard: "game", want: "game is running and holds its journal: stop it first (world stop)"},
		{name: "never started", shard: "lobby", want: "lobby has no container"},
		{name: "a package", shard: "./shards/game", want: "--docker needs a shard from world.toml"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			world := &worldOf{running: map[string]bool{"game": true}, stdout: okOutput}
			cmd := &Cmd{Docker: true, Shard: tt.shard, Dir: worldProject(t), run: failingBinary(t), world: world.open}

			var out bytes.Buffer

			err := cmd.replay(t.Context(), &out)
			require.ErrorContains(t, err, tt.want)
			assert.Equal(t, clierr.ExitUsage, clierr.ExitCode(err))
			assert.Empty(t, out.String())
			assert.Empty(t, world.mode, "nothing ran")
		})
	}
}

// TestReplayOfAWorldStartJournalThatCouldNotRun: the image's replay mode refused the journal.
// Its own words are the error, and the status is 2.
func TestReplayOfAWorldStartJournalThatCouldNotRun(t *testing.T) {
	t.Parallel()

	world := &worldOf{
		journals: map[string]docker.ShardJournal{"game": journalOf("game")},
		err:      errors.New("the shard's replay mode exited with status 2"),
	}
	cmd := &Cmd{Docker: true, Shard: "game", Dir: worldProject(t), run: failingBinary(t), world: world.open}

	err := cmd.replay(t.Context(), io.Discard)
	require.ErrorContains(t, err, "exited with status 2")
	assert.Equal(t, clierr.ExitUsage, clierr.ExitCode(err))
	assert.True(t, world.closed)
}

// TestReplayOfAJournalAnotherBuildWrote runs the real thing on what the review's cli-replay.log
// shows: a journal that another build of the shard wrote. A shard of the basic template runs
// in this test's process and writes a journal, and `world replay` replays it on the template's
// own binary, built and run by the go command. Every tick reproduces and none is verified: this
// process is another build, whose outcomes that binary does not check. The replay says so, not
// "replay ok", and exits with 3; --allow-unverified accepts it. Not parallel: it sets the tick
// rate the binary reads from the environment.
func TestReplayOfAJournalAnotherBuildWrote(t *testing.T) {
	t.Setenv("WORLD_TICK_RATE", strconv.Itoa(shardtest.TickRate))

	shard := shardtest.Start(t, shardtest.Options{})
	at := shard.WaitForTick(120)
	shard.Stop()

	var out bytes.Buffer

	cmd := &Cmd{Dir: shardtest.TemplateDir(t), Journal: shard.JournalDir, JSON: true}

	err := cmd.replay(t.Context(), &out)
	require.ErrorIs(t, err, ErrUnverified, out.String())
	assert.Equal(t, clierr.ExitUnverified, clierr.ExitCode(err))
	assert.True(t, clierr.IsSilent(err))

	var got Result
	require.NoError(t, json.Unmarshal(out.Bytes(), &got))

	assert.Equal(t, OutcomeUnverified, got.Outcome)
	assert.Equal(t, uint64(1), got.From)
	assert.GreaterOrEqual(t, got.To, at)
	assert.Equal(t, got.To, got.Ticks, "every tick from the first was replayed")
	assert.Equal(t, got.Ticks, got.Unverified, "no tick another build wrote is verified")
	assert.Zero(t, got.Verified)
	assert.Zero(t, got.Reconstructed, "a clean stop leaves no open tail")
	assert.Nil(t, got.OpenTail)
	assert.Len(t, got.Digest, 16)

	// What a person reads says it too, and nothing says that the replay checked the journal.
	out.Reset()

	text := &Cmd{Dir: shardtest.TemplateDir(t), Journal: shard.JournalDir}
	require.ErrorIs(t, text.replay(t.Context(), &out), ErrUnverified)
	assert.Contains(t, out.String(), fmt.Sprintf(
		"⚠ Replayed, but %d of %d ticks were not verified: %d written by another build, 0 reconstructed",
		got.Ticks, got.Ticks, got.Ticks))
	assert.NotContains(t, out.String(), "✔")

	// A part of it, by the shard's ID in world.toml, accepted as unverified.
	out.Reset()

	part := &Cmd{
		Shard:           "game",
		Dir:             shardtest.TemplateDir(t),
		Journal:         shard.JournalDir,
		From:            50,
		To:              99,
		AllowUnverified: true,
	}
	require.NoError(t, part.replay(t.Context(), &out), out.String())
	assert.Contains(t, out.String(), "⚠ Replayed, but 50 of 50 ticks were not verified")

	// A range the journal does not hold could not be replayed, which is not a divergence.
	past := &Cmd{Dir: shardtest.TemplateDir(t), Journal: shard.JournalDir, From: 1, To: got.To + 1000}

	err = past.replay(t.Context(), io.Discard)
	require.Error(t, err)
	require.NotErrorIs(t, err, ErrDiverged)
	assert.Equal(t, clierr.ExitUsage, clierr.ExitCode(err))
}

// TestReplayVerifiesAJournalItsBuildWrote: a journal logged under the simulation version of the
// template's binary is that binary's own, and its replay checks every tick against the outcome
// the journal records. Not parallel: it sets the tick rate the binary reads from the environment.
func TestReplayVerifiesAJournalItsBuildWrote(t *testing.T) {
	t.Setenv("WORLD_TICK_RATE", strconv.Itoa(shardtest.TickRate))

	version := shardtest.SimVersion(t, shardbin.Target{Dir: shardtest.TemplateDir(t), Package: "./server"})

	shard := shardtest.Start(t, shardtest.Options{SimVersion: version})
	at := shard.WaitForTick(120)
	shard.Stop()

	var out bytes.Buffer

	cmd := &Cmd{Dir: shardtest.TemplateDir(t), Journal: shard.JournalDir, JSON: true}
	require.NoError(t, cmd.replay(t.Context(), &out), out.String())

	var got Result
	require.NoError(t, json.Unmarshal(out.Bytes(), &got))

	assert.Equal(t, OutcomeOK, got.Outcome)
	assert.GreaterOrEqual(t, got.To, at)
	assert.Equal(t, got.To, got.Ticks)
	assert.Equal(t, got.Ticks, got.Verified, "every tick was checked against the journal")

	out.Reset()

	text := &Cmd{Shard: "game", Dir: shardtest.TemplateDir(t), Journal: shard.JournalDir, From: 50, To: 99}
	require.NoError(t, text.replay(t.Context(), &out), out.String())
	assert.Contains(t, out.String(), "✔ Replay verified all 50 ticks (50 to 99), final digest ")
}

func TestReplayCanceledExitsWithInterrupted(t *testing.T) {
	t.Parallel()

	t.Run("during replay run", func(t *testing.T) {
		t.Parallel()

		ctx, cancel := context.WithCancel(t.Context())
		cancel()

		cmd := command(t, &canned{err: context.Canceled})
		err := cmd.replay(ctx, io.Discard)
		require.ErrorIs(t, err, context.Canceled)
		assert.Equal(t, clierr.ExitInterrupted, clierr.ExitCode(err))
	})

	t.Run("during docker replayer lookup", func(t *testing.T) {
		t.Parallel()

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		world := &worldOf{
			journalErrFn: func() error {
				cancel()
				return errors.New("inspect aborted")
			},
		}
		cmd := &Cmd{Docker: true, Shard: "game", Dir: worldProject(t), run: failingBinary(t), world: world.open}

		err := cmd.replay(ctx, io.Discard)
		require.ErrorIs(t, err, context.Canceled)
		assert.Equal(t, clierr.ExitInterrupted, clierr.ExitCode(err))
		assert.False(t, clierr.ShouldPrint(err))
		assert.True(t, world.closed)
	})
}
