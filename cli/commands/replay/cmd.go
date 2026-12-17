// Package replay implements `world replay`: it replays a shard's journal on the shard's own
// binary, checks every tick against the outcome the journal records, and reports how each tick
// was checked and the first tick that did not reproduce.
package replay

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/argus-labs/world-engine/cli/internal/clierr"
	"github.com/argus-labs/world-engine/cli/internal/docker"
	"github.com/argus-labs/world-engine/cli/internal/docker/service"
	"github.com/argus-labs/world-engine/cli/internal/shardbin"
	"github.com/argus-labs/world-engine/cli/internal/telemetry"
	"github.com/argus-labs/world-engine/cli/internal/worldtoml"
)

// ErrDiverged is returned by `world replay` when a tick's outcome is not the one the journal
// records. The report has been printed by then.
var ErrDiverged = errors.New("world replay: the replay diverged from the journal")

// ErrUnverified is returned by `world replay` when no tick diverged and some could not be
// checked, unless --allow-unverified accepts that. The report has been printed by then.
var ErrUnverified = errors.New("world replay: replayed, but some ticks were not verified")

// Outcomes of a replay, as Result.Outcome states them.
const (
	// OutcomeOK: every tick replayed was verified.
	OutcomeOK = "ok"
	// OutcomeUnverified: no tick diverged, and some were reconstructed or unverified.
	OutcomeUnverified = "unverified"
	// OutcomeDiverged: a tick's outcome is not the one the journal records.
	OutcomeDiverged = "diverged"
)

// progressEvery is how many replayed ticks pass between two progress lines.
const progressEvery = 1000

// Cmd is the `world replay` command.
//
// By default replay uses the local journal from world dev and the same go run
// build. With --docker it uses the stopped instance's volume, image and
// environment, so it can verify the ticks recorded by world start.
//
// Exit status: 0 when every tick of the range was verified; 1 when a tick diverged; 2 when the
// replay could not be run (the shard does not build, the journal cannot be opened, it is in use
// by a serving shard); 3 when no tick diverged and some were not verified: the journal ends before
// their outcome, or another build of the shard wrote them. --allow-unverified makes that last
// case 0.
type Cmd struct {
	Shard   string `arg:"" optional:"" help:"Shard ID (default: the only shard), or a local Go package"`
	Docker  bool   `                   help:"Replay a stopped Docker shard using its image and volume"              xor:"source"`
	Local   bool   `                   help:"Use the journal from world dev"                                        xor:"source" hidden:""`
	Journal string `                   help:"Journal directory (default: journal/<instance> or WORLD_JOURNAL_DIR)"  xor:"source"           type:"path" placeholder:"DIR"`
	From    uint64 `                   help:"The first tick to replay (default: the oldest the journal can replay)"                                    placeholder:"TICK"`
	To      uint64 `                   help:"The last tick to replay (default: the journal's last)"                                                    placeholder:"TICK"`
	Digests bool   `                   help:"Print the state digest after every tick"`
	JSON    bool   `                   help:"Print the result as JSON instead of the progress and the report"                                                             name:"json"`
	Dir     string `                   help:"The project directory (default: the current one)"                                             type:"path" placeholder:"DIR"              short:"C"`

	// AllowUnverified accepts a replay that found nothing wrong and could not check every tick.
	AllowUnverified bool `help:"Accept unverified ticks (exit 0 instead of 3) if none diverge" name:"allow-unverified"`

	// run runs one mode of the shard binary. Tests replace it.
	run shardbin.Runner
	// world opens what runs a shard's image on the journal `world start` keeps for it. Tests
	// replace it.
	world func() (worldJournals, error)
}

// worldJournals runs a shard's image on the journal `world start` keeps for it: *docker.Client.
type worldJournals interface {
	ShardJournal(ctx context.Context, project, instance string) (docker.ShardJournal, error)
	RunShardMode(
		ctx context.Context,
		j docker.ShardJournal,
		stdout, stderr io.Writer,
		mode string,
		args ...string,
	) error
	Close() error
}

// openDocker connects to the Docker daemon `world start` runs the shards on.
func openDocker() (worldJournals, error) {
	dc, err := docker.NewClient(&service.Config{}, nil)
	if err != nil {
		return nil, fmt.Errorf("connect to Docker, which keeps the journals of 'world start': %w", err)
	}

	return dc, nil
}

// Run replays the journal and prints the result.
func (c *Cmd) Run(ctx context.Context) error {
	telemetry.PosthogCaptureEvent("replay-command", map[string]any{
		"ranged":  c.From != 0 || c.To != 0,
		"digests": c.Digests,
		"json":    c.JSON,
	})

	return c.replay(ctx, os.Stdout)
}

// TickDigest identifies one computed state in replay order, including the first divergence.
type TickDigest struct {
	Tick   uint64 `json:"tick"`
	Digest string `json:"digest"`
}

// Result is what a replay found, and what `world replay --json` prints.
type Result struct {
	// Outcome is OutcomeOK when every tick replayed was verified, OutcomeUnverified when none
	// diverged and some were not verified or the range ended at an open tail that aborted, and
	// OutcomeDiverged when one diverged.
	Outcome string `json:"outcome"`
	// Journal is the journal directory: when Volume is set, the directory the volume is mounted
	// at in the shard's image.
	Journal string `json:"journal"`
	// Volume is the Docker volume that holds the journal, when it is one `world start` keeps.
	Volume string `json:"volume,omitempty"`
	// From and To are the first and the last tick of the range. Both are zero when no tick of it
	// reproduced: the journal holds nothing to replay, or the range holds only an open tail that
	// aborted.
	From uint64 `json:"from"`
	To   uint64 `json:"to"`
	// Ticks counts the ticks that reproduced. Verified, Reconstructed and Unverified, which add up
	// to it, say how each was checked: verified, this build wrote it and reached the outcome the
	// journal records; reconstructed, the journal ends before its outcome, because the shard that
	// wrote it stopped in the tick (a crash or a kill) or is running it; unverified, another build
	// of the shard wrote it, and its outcome is not this build's to check.
	Ticks         uint64 `json:"ticks"`
	Verified      uint64 `json:"verified"`
	Reconstructed uint64 `json:"reconstructed"`
	Unverified    uint64 `json:"unverified"`
	// Digest is the state digest after the last tick that reproduced, as 16 hex digits. It is
	// empty when no tick was replayed, and after a divergence.
	Digest string `json:"digest,omitempty"`
	// Digests is included only with --json --digests. It can include one more entry
	// than Ticks, since the first tick that diverges does not count as reproduced.
	Digests []TickDigest `json:"digests,omitempty"`
	// OpenTail is set when the range reaches the journal's last tick and the journal does not
	// hold its outcome. When the tick committed in the replay it is To, counted reconstructed;
	// when it aborted it is past To, counted in none of the counts, and its reason names the
	// abort.
	OpenTail *OpenTail `json:"open_tail,omitempty"`
	// Divergence describes the first tick whose outcome was not the logged one, when the
	// outcome is OutcomeDiverged.
	Divergence *Divergence `json:"divergence,omitempty"`
}

// OpenTail is the last tick of a journal whose outcome the journal does not hold: the replay ran
// it, and could not check it.
type OpenTail struct {
	Tick uint64 `json:"tick"`
	// Reason says why the journal does not hold the outcome.
	Reason string `json:"reason"`
}

// Divergence is the first tick of a replay whose outcome was not the one the journal records.
type Divergence struct {
	Tick uint64 `json:"tick"`
	// Want is the digest the journal records for the tick and Got the one the replay computed,
	// each as 16 hex digits.
	Want string `json:"want"`
	Got  string `json:"got"`
	// Reason says what differed.
	Reason string `json:"reason"`
}

// Execute is Run with the place the output goes, for a program that reads the report itself.
func (c *Cmd) Execute(ctx context.Context, stdout io.Writer) error {
	return c.replay(ctx, stdout)
}

func (c *Cmd) replay(ctx context.Context, stdout io.Writer) error {
	replayer, err := c.replayer(ctx)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}

		return clierr.WithExitCode(err, clierr.ExitUsage)
	}
	defer replayer.close()

	if !c.JSON {
		fmt.Fprintf(stdout, "Replaying %s\n", replayer.what)
	}

	// The binary prints a line per tick and then its answer. The lines are read as they come, so
	// that a long replay shows where it is.
	reader, writer := io.Pipe()
	parsed := make(chan parseOutcome, 1)

	go func() {
		var trace []TickDigest

		result, parseErr := parse(reader, c.observer(stdout, &trace))
		if result != nil {
			result.Digests = trace
		}
		// Whatever is left is the binary's to write, and must not block it.
		_, _ = io.Copy(io.Discard, reader)

		parsed <- parseOutcome{result: result, err: parseErr}
	}()

	var stderr bytes.Buffer

	runErr := replayer.run(ctx, writer, &stderr, c.args(replayer.journal)...)
	_ = writer.Close()
	outcome := <-parsed

	if ctx.Err() != nil {
		return ctx.Err()
	}

	// The answer is what the binary printed. `go run` reports every failure of the binary with
	// the same status, so the status says nothing about which answer it is.
	switch {
	case outcome.err != nil:
		return clierr.WithExitCode(fmt.Errorf("world replay: %w", outcome.err), clierr.ExitUsage)
	case outcome.result == nil:
		return clierr.WithExitCode(couldNotRun(runErr, stderr.Bytes()), clierr.ExitUsage)
	}

	result := outcome.result
	result.Volume = replayer.volume

	if err := c.report(stdout, result); err != nil {
		return clierr.WithExitCode(err, clierr.ExitUsage)
	}

	// The answer is the result's, whatever --allow-unverified made the binary's exit status, and
	// the report is on standard output already: main prints nothing more.
	switch {
	case result.Outcome == OutcomeDiverged:
		return clierr.WithExitCode(
			clierr.NewSilent(fmt.Errorf("%w at tick %d", ErrDiverged, result.Divergence.Tick)),
			clierr.ExitFailed,
		)
	case result.Outcome == OutcomeUnverified && !c.AllowUnverified:
		return clierr.WithExitCode(
			clierr.NewSilent(fmt.Errorf("%w: %s", ErrUnverified, unverifiedSummary(result))),
			clierr.ExitUnverified,
		)
	default:
		return nil
	}
}

type parseOutcome struct {
	result *Result
	err    error
}

func (c *Cmd) args(journal string) []string {
	// Always with the per-tick lines: they are the progress.
	args := []string{"--journal", journal, "--digests"}

	if c.From != 0 {
		args = append(args, "--from", strconv.FormatUint(c.From, 10))
	}

	if c.To != 0 {
		args = append(args, "--to", strconv.FormatUint(c.To, 10))
	}

	if c.AllowUnverified {
		args = append(args, "--allow-unverified")
	}

	return args
}

// replayer is how the shard's replay mode runs, and what a person is told it replays.
type replayer struct {
	what    string
	journal string
	// volume is the Docker volume that holds the journal, when it is one `world start` keeps.
	volume string
	run    func(ctx context.Context, stdout, stderr io.Writer, args ...string) error
	close  func()
}

// replayer pairs each journal with the binary that recorded it.
func (c *Cmd) replayer(ctx context.Context) (replayer, error) {
	target, err := shardbin.Resolve(c.Dir, c.Shard)
	if err != nil {
		return replayer{}, err
	}

	worldtoml.WarnUnknownKeys(os.Stderr, target.UnknownKeys)

	if !c.Docker {
		journal, err := c.localJournal(target)
		if err != nil {
			return replayer{}, err
		}

		run := c.run
		if run == nil {
			run = shardbin.Run
		}

		return replayer{
			what:    fmt.Sprintf("%s on %s", journal, target.Package),
			journal: journal,
			run: func(ctx context.Context, stdout, stderr io.Writer, args ...string) error {
				return run(ctx, target, stdout, stderr, "replay", args...)
			},
			close: func() {},
		}, nil
	}

	if target.Instance == "" {
		return replayer{}, fmt.Errorf(
			"--docker needs a shard from %s. Use --journal DIR for the Go package %s",
			worldtoml.FileName, target.Package,
		)
	}

	open := c.world
	if open == nil {
		open = openDocker
	}

	world, err := open()
	if err != nil {
		return replayer{}, err
	}

	journal, err := world.ShardJournal(ctx, target.Project, target.Instance)
	if err != nil {
		_ = world.Close()

		return replayer{}, worldJournalError(target.Instance, err)
	}

	return replayer{
		what: fmt.Sprintf("the journal of %s (volume %s) on its image %s (%s)",
			target.Instance, journal.Volume, journal.ImageName, shortImageID(journal.Image)),
		volume:  journal.Volume,
		journal: service.ShardJournalDir,
		run: func(ctx context.Context, stdout, stderr io.Writer, args ...string) error {
			return world.RunShardMode(ctx, journal, stdout, stderr, "replay", args...)
		},
		close: func() { _ = world.Close() },
	}, nil
}

func (c *Cmd) localJournal(target shardbin.Target) (string, error) {
	if dir := cmp.Or(c.Journal, os.Getenv("WORLD_JOURNAL_DIR")); dir != "" {
		// The binary can run in a different directory from the caller.
		return filepath.Abs(dir)
	}

	dir := target.DevJournal()
	if _, err := os.Stat(dir); errors.Is(err, os.ErrNotExist) {
		return "", fmt.Errorf("no local journal at %s. Record a run with 'world dev' without --watch or --ephemeral. "+
			"For a stopped Docker shard, add --docker to 'world replay'", dir)
	}

	return dir, nil
}

// worldJournalError says why the journal `world start` keeps for an instance cannot be replayed,
// and what to do.
func worldJournalError(instance string, err error) error {
	switch {
	case errors.Is(err, docker.ErrShardRunning):
		return fmt.Errorf("world replay: %s is running and holds its journal: stop it first (world stop)", instance)
	case errors.Is(err, docker.ErrNoShardContainer):
		return fmt.Errorf("world replay: %s has no container, so no journal from 'world start': "+
			"run it with 'world start', or replay a journal directory with --journal DIR", instance)
	case errors.Is(err, docker.ErrNoShardJournal):
		return fmt.Errorf("world replay: the container of %s keeps no journal volume (an older world CLI "+
			"created it): run 'world start' again with this one", instance)
	default:
		return fmt.Errorf("world replay: the journal of %s: %w", instance, err)
	}
}

// shortImageID is an image ID as `docker images` shows it.
func shortImageID(id string) string {
	const shown = 12

	hex := strings.TrimPrefix(id, "sha256:")
	if len(hex) > shown {
		hex = hex[:shown]
	}

	return hex
}

// observer returns what is done with each replayed tick: its digest is printed when --digests
// asks for it, and otherwise a progress line every progressEvery ticks. With --json nothing is
// printed until the result.
func (c *Cmd) observer(stdout io.Writer, trace *[]TickDigest) func(tick uint64, digest string, count uint64) {
	switch {
	case c.JSON && c.Digests:
		return func(tick uint64, digest string, _ uint64) {
			*trace = append(*trace, TickDigest{Tick: tick, Digest: digest})
		}
	case c.JSON:
		return func(uint64, string, uint64) {}
	case c.Digests:
		return func(tick uint64, digest string, _ uint64) {
			fmt.Fprintf(stdout, "tick=%d digest=%s\n", tick, digest)
		}
	default:
		return func(tick uint64, _ string, count uint64) {
			if count%progressEvery == 0 {
				fmt.Fprintf(stdout, "  replayed %d ticks, through tick %d\n", count, tick)
			}
		}
	}
}

// report prints the result: as JSON, or as the lines a person reads.
func (c *Cmd) report(stdout io.Writer, result *Result) error {
	if c.JSON {
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")

		if err := enc.Encode(result); err != nil {
			return fmt.Errorf("encode the result: %w", err)
		}

		return nil
	}

	switch {
	case result.Outcome == OutcomeDiverged:
		d := result.Divergence

		fmt.Fprintf(stdout, "✖ Replay diverged at tick %d: %s\n", d.Tick, d.Reason)
		fmt.Fprintf(stdout, "  the journal records digest %s, the replay computed %s\n", d.Want, d.Got)
		fmt.Fprintf(stdout, "  %d ticks reproduced before it (ticks %d to %d were asked for)%s\n",
			result.Ticks, result.From, result.To, notVerified(result))
	case result.Outcome == OutcomeUnverified:
		if result.Ticks == 0 {
			fmt.Fprintf(stdout, "⚠ Replayed nothing that could be checked: %s\n", unverifiedSummary(result))
		} else {
			fmt.Fprintf(stdout, "⚠ Replayed, but %s (ticks %d to %d), final digest %s\n",
				unverifiedSummary(result), result.From, result.To, result.Digest)
		}

		if result.Unverified > 0 {
			fmt.Fprintf(stdout, "  %d written by another build of the shard: their outcomes are not this build's "+
				"to check; replay the journal on the build that wrote it to verify them\n", result.Unverified)
		}

		if tail := result.OpenTail; tail != nil {
			fmt.Fprintf(stdout, "  tick %d is the journal's open tail: %s\n", tail.Tick, tail.Reason)
		}
	case result.Ticks == 0:
		fmt.Fprintf(stdout, "✔ Nothing to replay: the journal holds no tick after its newest snapshot\n")
	default:
		fmt.Fprintf(stdout, "✔ Replay verified all %d ticks (%d to %d), final digest %s\n",
			result.Ticks, result.From, result.To, result.Digest)
	}

	return nil
}

// unverifiedSummary says what a replay did not verify, and why: the ticks it ran and could not
// check, and an open tail that aborted, which it could not run to an outcome at all.
func unverifiedSummary(result *Result) string {
	var parts []string

	if n := result.Reconstructed + result.Unverified; n > 0 || !tailAborted(result) {
		parts = append(
			parts,
			fmt.Sprintf("%d of %d ticks were not verified: %d written by another build, %d reconstructed",
				n, result.Ticks, result.Unverified, result.Reconstructed),
		)
	}

	if tailAborted(result) {
		parts = append(parts, fmt.Sprintf(
			"the journal's last tick, %d, aborted and the journal does not say how it ended", result.OpenTail.Tick))
	}

	return strings.Join(parts, "; ")
}

// tailAborted reports whether the replay ended before the journal's open tail: the tail aborted,
// and is counted in none of the counts.
func tailAborted(result *Result) bool {
	return result.OpenTail != nil && result.OpenTail.Tick > result.To
}

// notVerified notes, in a divergence's report, the ticks before it that were not verified.
func notVerified(result *Result) string {
	if result.Reconstructed+result.Unverified == 0 {
		return ""
	}

	return fmt.Sprintf(", %d of them not verified: %d written by another build, %d reconstructed",
		result.Reconstructed+result.Unverified, result.Unverified, result.Reconstructed)
}

// couldNotRun is the error for a binary that printed no answer: it did not build, or its replay
// mode refused its arguments or its journal.
func couldNotRun(runErr error, stderr []byte) error {
	detail := shardbin.Diagnostics(stderr)

	switch {
	case detail != "":
		return fmt.Errorf("world replay could not run the shard's replay mode:\n%s", detail)
	case runErr != nil:
		return fmt.Errorf("world replay could not run the shard's replay mode: %w", runErr)
	default:
		return errors.New("world replay: the shard's replay mode printed no result; " +
			"does the shard start with world.Main or server.Main?")
	}
}

// scanLimit bounds one line of the binary's output. A divergence line quotes the reason, which
// can carry a panic message.
const scanLimit = 1 << 20

// newScanner returns a line scanner that takes the long lines a divergence can print.
func newScanner(r io.Reader) *bufio.Scanner {
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 0, 64<<10), scanLimit)

	return scanner
}
