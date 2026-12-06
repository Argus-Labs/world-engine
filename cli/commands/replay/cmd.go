// Package replay implements `world replay`: it replays a shard's journal on the shard's own
// binary and reports whether every tick reproduced, and the first tick that did not.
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

	"github.com/rotisserie/eris"

	pkgerrors "github.com/argus-labs/world-engine/cli/internal/errors"
	"github.com/argus-labs/world-engine/cli/internal/shardbin"
	"github.com/argus-labs/world-engine/cli/internal/telemetry"
)

// ErrDiverged is returned by `world replay` when a tick's outcome is not the one the journal
// records. The report has been printed by then.
var ErrDiverged = errors.New("world replay: the replay diverged from the journal")

// progressEvery is how many replayed ticks pass between two progress lines.
const progressEvery = 1000

// Cmd is the `world replay` command.
//
// Exit status: 0 when every tick of the range reproduced; 1 when a tick diverged; 2 when the
// replay could not be run (the shard does not build, the journal cannot be opened, it is in use
// by a serving shard).
type Cmd struct {
	Shard   string `arg:"" optional:"" help:"The shard to replay: its ID in world.toml, which builds it under the project, shard ID and tick rate 'world start' serves it with, or the Go package of its main (./shards/game), which builds it as 'go run' does. Default: the project's only shard."`
	Journal string `                   help:"The journal directory to replay. It must not be in use by a serving shard."                                                                                                                                                                             required:"" type:"path" placeholder:"DIR"`
	From    uint64 `                   help:"The first tick to replay (default: the oldest the journal can replay)"                                                                                                                                                                                                          placeholder:"TICK"`
	To      uint64 `                   help:"The last tick to replay (default: the journal's last)"                                                                                                                                                                                                                          placeholder:"TICK"`
	Digests bool   `                   help:"Print the state digest after every tick"`
	JSON    bool   `                   help:"Print the result as JSON instead of the progress and the report"                                                                                                                                                                                                                                   name:"json"`
	Dir     string `                   help:"The project directory (default: the current one)"                                                                                                                                                                                                                   type:"path" placeholder:"DIR"              short:"C"`

	// run runs one mode of the shard binary. Tests replace it.
	run shardbin.Runner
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
	// Journal is the journal directory.
	Journal string `json:"journal"`
	// From and To are the first and the last tick of the range. Both are zero when the journal
	// holds nothing to replay.
	From uint64 `json:"from"`
	To   uint64 `json:"to"`
	// Ticks counts the ticks that reproduced.
	Ticks uint64 `json:"ticks"`
	// Digest is the state digest after the last tick that reproduced, as 16 hex digits. It is
	// empty when no tick was replayed, and after a divergence.
	Digest string `json:"digest,omitempty"`
	// Diverged is set when a tick's outcome was not the logged one. Divergence then describes
	// that tick, the first such.
	Diverged   bool        `json:"diverged"`
	Divergence *Divergence `json:"divergence,omitempty"`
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

	run := c.run
	if run == nil {
		run = shardbin.Run
	}

	if !c.JSON {
		fmt.Fprintf(stdout, "Replaying %s on %s\n", c.Journal, target.Package)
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

	runErr := run(ctx, target, writer, &stderr, "replay", args...)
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

	if err := c.report(stdout, outcome.result); err != nil {
		return pkgerrors.WithExitCode(err, pkgerrors.ExitUsage)
	}

	if outcome.result.Diverged {
		// The report is on standard output already: main prints nothing more.
		return pkgerrors.WithExitCode(
			pkgerrors.NewSilent(fmt.Errorf("%w at tick %d", ErrDiverged, outcome.result.Divergence.Tick)),
			pkgerrors.ExitFailed,
		)
	}

	return nil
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

	// The binary runs in the project directory, which need not be where the path was written.
	journal, err := filepath.Abs(c.Journal)
	if err != nil {
		return shardbin.Target{}, nil, eris.Wrap(err, "resolve the journal directory")
	}

	c.Journal = journal

	// Always with the per-tick lines: they are the progress.
	args := []string{"--journal", journal, "--digests"}

	if c.From != 0 {
		args = append(args, "--from", strconv.FormatUint(c.From, 10))
	}

	if c.To != 0 {
		args = append(args, "--to", strconv.FormatUint(c.To, 10))
	}

	return target, args, nil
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
	case result.Diverged:
		d := result.Divergence

		fmt.Fprintf(stdout, "✖ Replay diverged at tick %d: %s\n", d.Tick, d.Reason)
		fmt.Fprintf(stdout, "  the journal records digest %s, the replay computed %s\n", d.Want, d.Got)
		fmt.Fprintf(stdout, "  %d ticks reproduced before it (ticks %d to %d were asked for)\n",
			result.Ticks, result.From, result.To)
	case result.Ticks == 0 && result.To == 0:
		fmt.Fprintf(stdout, "✔ Nothing to replay: the journal holds no tick after its newest snapshot\n")
	default:
		fmt.Fprintf(stdout, "✔ Replay reproduced %d ticks (%d to %d), final digest %s\n",
			result.Ticks, result.From, result.To, result.Digest)
	}

	return nil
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
