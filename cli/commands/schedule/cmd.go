// Package schedule implements `world schedule`: it asks a shard's own binary for its schedule
// and prints the stages, the systems in the order they run, and what each one reads and writes.
package schedule

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"text/tabwriter"

	"github.com/rotisserie/eris"

	pkgerrors "github.com/argus-labs/world-engine/cli/internal/errors"
	"github.com/argus-labs/world-engine/cli/internal/shardbin"
	"github.com/argus-labs/world-engine/cli/internal/telemetry"
)

// Cmd is the `world schedule` command.
//
// Exit status: 0 when the schedule was printed; 2 when it could not be had (the shard does not
// build, or its manifest is refused).
type Cmd struct {
	Shard string `arg:"" optional:"" help:"The shard to describe: its ID in world.toml, or the Go package of its main (./shards/game). Default: the project's only shard."`
	JSON  bool   `                   help:"Print the schedule as JSON, as the shard binary states it"                                                                      name:"json"`
	Dir   string `                   help:"The project directory (default: the current one)"                                                                                           type:"path" placeholder:"DIR" short:"C"`

	// run runs one mode of the shard binary. Tests replace it.
	run shardbin.Runner
}

// Schedule is a shard's schedule as its binary states it: what `world schedule --json` prints.
type Schedule struct {
	// TickRate is the number of ticks the shard runs a second.
	TickRate int `json:"tick_rate"`
	// Stages are the shard's stages in the order they run. Empty when it declares none.
	Stages []string `json:"stages"`
	// Init holds the systems that run once, before the first tick, in order.
	Init []System `json:"init"`
	// Systems holds the systems of a tick, in the order they run.
	Systems []System `json:"systems"`
}

// System is one system of a schedule and what it touches. Every name is a wire name
// ("game.Health").
type System struct {
	Name   string `json:"name"`
	Module string `json:"module"`
	// Stage is the stage the system runs in, empty when the shard declares none.
	Stage string `json:"stage"`
	// Wave numbers the group of adjacent systems whose access does not conflict. The shard runs
	// its systems one after another whatever the wave: it says what could run side by side.
	Wave int `json:"wave"`
	// Reads and Writes name the components and singletons it reads and writes.
	Reads  []string `json:"reads"`
	Writes []string `json:"writes"`
	// Sends and Receives name its signals, Commands the commands it takes, Emits its events.
	Sends    []string `json:"sends"`
	Receives []string `json:"receives"`
	Commands []string `json:"commands"`
	Emits    []string `json:"emits"`
	// Durable names the commands among Commands that the game declared durable: their replies
	// wait for the shard's journal. A shard from before the mark leaves it out.
	Durable []string `json:"durable,omitempty"`
	// Pushes and Drains name its queues, Posts its outboxes, Resources the derived resources it
	// holds.
	Pushes    []string `json:"pushes"`
	Drains    []string `json:"drains"`
	Posts     []string `json:"posts"`
	Resources []string `json:"resources"`
	// Entities is set when it can spawn and destroy entities, Reset when it can ask for a reset
	// of the run.
	Entities bool `json:"entities"`
	Reset    bool `json:"reset"`
}

// Run prints the shard's schedule.
func (c *Cmd) Run(ctx context.Context) error {
	telemetry.PosthogCaptureEvent("schedule-command", map[string]any{"json": c.JSON})

	return c.schedule(ctx, os.Stdout)
}

// schedule is Run with the place the output goes.
func (c *Cmd) schedule(ctx context.Context, stdout io.Writer) error {
	if err := c.print(ctx, stdout); err != nil {
		return pkgerrors.WithExitCode(err, pkgerrors.ExitUsage)
	}

	return nil
}

func (c *Cmd) print(ctx context.Context, stdout io.Writer) error {
	target, err := shardbin.Resolve(c.Dir, c.Shard)
	if err != nil {
		return err //nolint:wrapcheck // it says which shard and why already
	}

	run := c.run
	if run == nil {
		run = shardbin.Run
	}

	var out, stderr bytes.Buffer

	runErr := run(ctx, target, &out, &stderr, "schedule", "--json")

	// The answer is the document the binary printed. Without one, what it wrote to standard
	// error says why: the build's errors, or the host refusing the manifest.
	// A field a later host adds is not an error: the document is passed on whole with --json.
	var schedule Schedule
	if err := json.Unmarshal(out.Bytes(), &schedule); err != nil {
		return couldNotRun(target, runErr, err, stderr.Bytes())
	}

	if c.JSON {
		// As the binary states it, byte for byte: the document is the host's to define.
		if _, err := stdout.Write(out.Bytes()); err != nil {
			return eris.Wrap(err, "write the schedule")
		}

		return nil
	}

	return render(stdout, target, &schedule)
}

// couldNotRun is the error for a binary that printed no schedule.
func couldNotRun(target shardbin.Target, runErr, decodeErr error, stderr []byte) error {
	detail := shardbin.Diagnostics(stderr)

	switch {
	case detail != "":
		return eris.Errorf("world schedule could not run the schedule mode of %s:\n%s", target.Package, detail)
	case runErr != nil:
		return eris.Wrapf(runErr, "world schedule could not run the schedule mode of %s", target.Package)
	default:
		return eris.Wrapf(decodeErr, "world schedule: %s printed no schedule; is the shard built on the Cardinal "+
			"host (host.Main)?", target.Package)
	}
}

// render prints the schedule as a person reads it: the tick rate, the stages, then a table of
// the systems that run once and a table of the systems of a tick.
func render(stdout io.Writer, target shardbin.Target, schedule *Schedule) error {
	var out bytes.Buffer

	fmt.Fprintf(&out, "Schedule of %s\n\n", target.Package)
	fmt.Fprintf(&out, "Tick rate: %d ticks a second\n", schedule.TickRate)

	if len(schedule.Stages) == 0 {
		fmt.Fprintf(&out, "Stages:    none declared, every system runs in the one stage\n")
	} else {
		fmt.Fprintf(&out, "Stages:    %s\n", strings.Join(schedule.Stages, " → "))
	}

	if err := table(&out, "Init systems (run once, before the first tick)", schedule.Init); err != nil {
		return err
	}

	if err := table(&out, "Tick systems (in the order they run)", schedule.Systems); err != nil {
		return err
	}

	if _, err := stdout.Write(out.Bytes()); err != nil {
		return eris.Wrap(err, "write the schedule")
	}

	return nil
}

// table prints one list of systems under a heading.
func table(out io.Writer, heading string, systems []System) error {
	fmt.Fprintf(out, "\n%s\n", heading)

	if len(systems) == 0 {
		fmt.Fprintf(out, "  none\n")

		return nil
	}

	w := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)

	fmt.Fprintf(w, "  #\tSTAGE\tWAVE\tSYSTEM\tREADS\tWRITES\tALSO\n")

	for i := range systems {
		sys := &systems[i]

		fmt.Fprintf(w, "  %s\t%s\t%d\t%s\t%s\t%s\t%s\n",
			strconv.Itoa(i), dash(sys.Stage), sys.Wave, sys.Name, names(sys.Reads), names(sys.Writes), also(sys))
	}

	if err := w.Flush(); err != nil {
		return eris.Wrap(err, "lay out the schedule")
	}

	return nil
}

// also lists what a system touches beside the state it reads and writes.
func also(sys *System) string {
	var parts []string

	for _, access := range []struct {
		label string
		names []string
	}{
		{"receives", sys.Receives}, {"sends", sys.Sends}, {"commands", commands(sys)}, {"emits", sys.Emits},
		{"pushes", sys.Pushes}, {"drains", sys.Drains}, {"posts", sys.Posts}, {"resources", sys.Resources},
	} {
		if len(access.names) > 0 {
			parts = append(parts, access.label+" "+strings.Join(access.names, ", "))
		}
	}

	if sys.Entities {
		parts = append(parts, "spawns or destroys entities")
	}

	if sys.Reset {
		parts = append(parts, "can reset the run")
	}

	return dash(strings.Join(parts, "; "))
}

// commands names a system's commands, each durable one marked so.
func commands(sys *System) []string {
	out := make([]string, len(sys.Commands))

	for i, name := range sys.Commands {
		out[i] = name

		for _, durable := range sys.Durable {
			if durable == name {
				out[i] = name + " (durable)"
			}
		}
	}

	return out
}

func names(list []string) string {
	return dash(strings.Join(list, ", "))
}

// dash stands in for an empty cell, so that a column never reads as missing.
func dash(s string) string {
	if s == "" {
		return "-"
	}

	return s
}
