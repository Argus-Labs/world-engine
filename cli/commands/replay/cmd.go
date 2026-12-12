// Package replay implements `world replay`: it replays a shard's journal on the shard's own
// binary, checks every tick against the outcome the journal records, and reports how each tick
// was checked and the first tick that did not reproduce.
package replay

import (
	"bufio"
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

	"github.com/rotisserie/eris"

	pkgerrors "github.com/argus-labs/world-engine/cli/internal/errors"
	"github.com/argus-labs/world-engine/cli/internal/shardbin"
	"github.com/argus-labs/world-engine/cli/internal/telemetry"
	"github.com/argus-labs/world-engine/cli/pkg/docker"
	"github.com/argus-labs/world-engine/cli/pkg/docker/service"
	worldtoml "github.com/argus-labs/world-engine/cli/pkg/toml"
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
// Without --journal it replays the journal `world start` keeps for a shard of world.toml, in the
// instance's Docker volume, on the binary of the image that last ran on it, under the
// environment it ran with: the build and the configuration that wrote the journal, so that every
// tick they wrote is verified. With --journal it replays a journal directory on the shard's
// binary, built here by the go command.
//
// Exit status: 0 when every tick of the range was verified; 1 when a tick diverged; 2 when the
// replay could not be run (the shard does not build, the journal cannot be opened, it is in use
// by a serving shard); 3 when no tick diverged and some were not verified: the journal ends before
// their outcome, or another build of the shard wrote them. --allow-unverified makes that last
// case 0.
type Cmd struct {
	Shard   string `arg:"" optional:"" help:"The shard to replay: its ID in world.toml (or an instance of a pool, game-2), or, with --journal, the Go package of its main (./shards/game), which builds it as 'go run' does. With --journal, a shard named by ID is built under the project, shard ID and tick rate 'world start' serves it with. Default: the project's only shard."`
	Journal string `                   help:"The journal directory to replay, on the shard's binary built here. Without it, the journal 'world start' keeps for the shard is replayed on the shard's image; stop the shard first (world stop). A journal must not be in use by a serving shard."                                                                                      type:"path" placeholder:"DIR"`
	From    uint64 `                   help:"The first tick to replay (default: the oldest the journal can replay)"                                                                                                                                                                                                                                                                               placeholder:"TICK"`
	To      uint64 `                   help:"The last tick to replay (default: the journal's last)"                                                                                                                                                                                                                                                                                               placeholder:"TICK"`
	Digests bool   `                   help:"Print the state digest after every tick"`
	JSON    bool   `                   help:"Print the result as JSON instead of the progress and the report"                                                                                                                                                                                                                                                                                                        name:"json"`
	Dir     string `                   help:"The project directory (default: the current one)"                                                                                                                                                                                                                                                                                        type:"path" placeholder:"DIR"              short:"C"`

	// AllowUnverified accepts a replay that found nothing wrong and could not check every tick.
	AllowUnverified bool `help:"Exit with 0, not 3, when no tick diverged and some could not be verified: ticks another build of the shard wrote, or a last tick whose outcome the journal does not hold" name:"allow-unverified"`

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
		return nil, eris.Wrap(err, "connect to Docker, which keeps the journals of 'world start'")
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
	target, args, err := c.plan()
	if err != nil {
		return pkgerrors.WithExitCode(err, pkgerrors.ExitUsage)
	}

	replayer, err := c.replayer(ctx, target)
	if err != nil {
		return pkgerrors.WithExitCode(err, pkgerrors.ExitUsage)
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
		result, parseErr := parse(reader, c.observer(stdout))
		// Whatever is left is the binary's to write, and must not block it.
		_, _ = io.Copy(io.Discard, reader)

		parsed <- parseOutcome{result: result, err: parseErr}
	}()

	var stderr bytes.Buffer

	runErr := replayer.run(ctx, writer, &stderr, args...)
	_ = writer.Close()
	outcome := <-parsed

	// The answer is what the binary printed. `go run` reports every failure of the binary with
	// the same status, so the status says nothing about which answer it is.
	switch {
	case outcome.err != nil:
		return pkgerrors.WithExitCode(eris.Wrap(outcome.err, "world replay"), pkgerrors.ExitUsage)
	case outcome.result == nil:
		return pkgerrors.WithExitCode(couldNotRun(runErr, stderr.Bytes()), pkgerrors.ExitUsage)
	}

	result := outcome.result
	result.Volume = replayer.volume

	if err := c.report(stdout, result); err != nil {
		return pkgerrors.WithExitCode(err, pkgerrors.ExitUsage)
	}

	// The answer is the result's, whatever --allow-unverified made the binary's exit status, and
	// the report is on standard output already: main prints nothing more.
	switch {
	case result.Outcome == OutcomeDiverged:
		return pkgerrors.WithExitCode(
			pkgerrors.NewSilent(fmt.Errorf("%w at tick %d", ErrDiverged, result.Divergence.Tick)),
			pkgerrors.ExitFailed,
		)
	case result.Outcome == OutcomeUnverified && !c.AllowUnverified:
		return pkgerrors.WithExitCode(
			pkgerrors.NewSilent(fmt.Errorf("%w: %s", ErrUnverified, unverifiedSummary(result))),
			pkgerrors.ExitUnverified,
		)
	default:
		return nil
	}
}

type parseOutcome struct {
	result *Result
	err    error
}

// plan resolves the shard binary and builds the arguments of its replay mode.
func (c *Cmd) plan() (shardbin.Target, []string, error) {
	target, err := shardbin.Resolve(c.Dir, c.Shard)
	if err != nil {
		return shardbin.Target{}, nil, err
	}

	// The journal `world start` keeps is mounted where the shard's image keeps it.
	journal := service.ShardJournalDir

	switch {
	case c.Journal != "":
		// The binary runs in the project directory, which need not be where the path was written.
		if journal, err = filepath.Abs(c.Journal); err != nil {
			return shardbin.Target{}, nil, eris.Wrap(err, "resolve the journal directory")
		}

		c.Journal = journal
	case target.Instance == "":
		return shardbin.Target{}, nil, eris.Errorf(
			"name the journal directory to replay with --journal DIR: %s is a Go package, and only a shard of "+
				"%s has a journal that 'world start' keeps", target.Package, worldtoml.FileName)
	}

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

	return target, args, nil
}

// replayer is how the shard's replay mode runs, and what a person is told it replays.
type replayer struct {
	what string
	// volume is the Docker volume that holds the journal, when it is one `world start` keeps.
	volume string
	run    func(ctx context.Context, stdout, stderr io.Writer, args ...string) error
	close  func()
}

// replayer returns how to run the shard's replay mode: with --journal, on the shard's binary,
// built here by the go command; without it, on the image of the shard's container, on the journal
// `world start` keeps in the instance's volume.
func (c *Cmd) replayer(ctx context.Context, target shardbin.Target) (replayer, error) {
	if c.Journal != "" {
		run := c.run
		if run == nil {
			run = shardbin.Run
		}

		return replayer{
			what: fmt.Sprintf("%s on %s", c.Journal, target.Package),
			run: func(ctx context.Context, stdout, stderr io.Writer, args ...string) error {
				return run(ctx, target, stdout, stderr, "replay", args...)
			},
			close: func() {},
		}, nil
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
		volume: journal.Volume,
		run: func(ctx context.Context, stdout, stderr io.Writer, args ...string) error {
			return world.RunShardMode(ctx, journal, stdout, stderr, "replay", args...)
		},
		close: func() { _ = world.Close() },
	}, nil
}

// worldJournalError says why the journal `world start` keeps for an instance cannot be replayed,
// and what to do.
func worldJournalError(instance string, err error) error {
	switch {
	case errors.Is(err, docker.ErrShardRunning):
		return eris.Errorf("world replay: %s is running and holds its journal: stop it first (world stop)", instance)
	case errors.Is(err, docker.ErrNoShardContainer):
		return eris.Errorf("world replay: %s has no container, so no journal from 'world start': "+
			"run it with 'world start', or replay a journal directory with --journal DIR", instance)
	case errors.Is(err, docker.ErrNoShardJournal):
		return eris.Errorf("world replay: the container of %s keeps no journal volume (an older world CLI "+
			"created it): run 'world start' again with this one", instance)
	default:
		return eris.Wrapf(err, "world replay: the journal of %s", instance)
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
func (c *Cmd) observer(stdout io.Writer) func(tick uint64, digest string, count uint64) {
	switch {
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
			return eris.Wrap(err, "encode the result")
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
		return eris.Errorf("world replay could not run the shard's replay mode:\n%s", detail)
	case runErr != nil:
		return eris.Wrap(runErr, "world replay could not run the shard's replay mode")
	default:
		return eris.New("world replay: the shard's replay mode printed no result; " +
			"is the shard built on the Cardinal host (host.Main)?")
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
