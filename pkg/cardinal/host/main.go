package host

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/goccy/go-json"

	"github.com/argus-labs/world-engine/pkg/cardinal"
	"github.com/argus-labs/world-engine/pkg/cardinal/journal"
	"github.com/argus-labs/world-engine/pkg/cardinal/wire"
)

// Exit codes of Main.
const (
	// ExitOK: the mode did what it was asked, and found nothing wrong.
	ExitOK = 0
	// ExitFailed: the mode ran and its answer is no. A replay diverged; a shard stopped by itself.
	ExitFailed = 1
	// ExitUsage: the mode could not run. The arguments or the environment are wrong, the journal
	// cannot be opened, the shard cannot be built.
	ExitUsage = 2
)

const usage = `usage: <game> [mode]

With no mode the game serves its shard, configured from the environment, until it is told to stop.

Modes:
  replay --journal <dir> [--from N] [--to N] [--digests]
        Replay the ticks of a journal and check each against the digest the journal records.
  schedule [--json]
        Print the order the shard runs its systems in.
  version
        Print the protocol epoch and the schema hash of this build.
`

// Main is a game's main: the game's binary calls it with its modules, after Wire and Configure.
// It reads its mode from the command line and exits the process with one of the Exit codes.
//
// With no arguments it serves the shard: Run(FromEnv(), mods...). The other modes are documented
// in the package documentation, with what each prints.
func Main(mods ...cardinal.ModuleDef) {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr, FromEnv, mods))
}

// run is Main without the process: the arguments after the program's name, where to print, and
// where the options come from.
func run(args []string, stdout, stderr io.Writer, options func() Options, mods []cardinal.ModuleDef) int {
	if len(args) == 0 {
		if err := Run(options(), mods...); err != nil {
			fmt.Fprintln(stderr, err)

			if isUsage(err) {
				return ExitUsage
			}

			return ExitFailed
		}

		return ExitOK
	}

	var err error

	switch mode, rest := args[0], args[1:]; mode {
	case "replay":
		err = replayMode(rest, stdout, stderr, options(), mods)
	case "schedule":
		err = scheduleMode(rest, stdout, stderr, options(), mods)
	case "version":
		err = versionMode(rest, stdout, stderr, options(), mods)
	case "help", "-h", "-help", "--help":
		fmt.Fprint(stdout, usage)

		return ExitOK
	default:
		fmt.Fprintf(stderr, "unknown mode %q\n\n%s", mode, usage)

		return ExitUsage
	}

	var diverged *journal.DivergenceError

	switch {
	case err == nil:
		return ExitOK
	case errors.As(err, &diverged):
		// Already on stdout, where the answer goes.
		return ExitFailed
	case errors.Is(err, flag.ErrHelp):
		return ExitOK
	default:
		fmt.Fprintln(stderr, err)

		return ExitUsage
	}
}

// errUsage marks an error of configuration, as opposed to a shard that started and then stopped.
var errUsage = errors.New("host: the shard cannot start as configured")

func isUsage(err error) bool {
	return errors.Is(err, errUsage)
}

// build builds the shard of a mode that does not serve it, and binds it to the game's lock.
func build(opts *Options, genesis time.Time, mods []cardinal.ModuleDef) (*cardinal.Shard, *wire.Catalog, error) {
	if opts.err != nil {
		return nil, nil, opts.err
	}

	if opts.Lock == "" {
		return nil, nil, errors.New(
			"host: no wire lock: call host.Wire with the game's WireLock and WireCodecs before host.Main")
	}

	if opts.TickRate == 0 {
		opts.TickRate = cardinal.DefaultTickRate
	}

	shard, err := cardinal.NewShard(opts.shardOptions(genesis), mods...)
	if err != nil {
		return nil, nil, fmt.Errorf("host: build the shard: %w", err)
	}

	catalog, err := wire.BindText(shard.Schema(), opts.Lock, opts.Codecs...)
	if err != nil {
		return nil, nil, fmt.Errorf("host: the shard's schema does not match its wire lock: %w", err)
	}

	return shard, catalog, nil
}

// -------------------------------------------------------------------------------------------------
// replay
// -------------------------------------------------------------------------------------------------

func replayMode(args []string, stdout, stderr io.Writer, opts Options, mods []cardinal.ModuleDef) error {
	flags := flag.NewFlagSet("replay", flag.ContinueOnError)
	flags.SetOutput(stderr)

	dir := flags.String("journal", "", "the journal directory (required)")
	from := flags.Uint64("from", 0, "the first tick to replay (default: the oldest the journal can)")
	to := flags.Uint64("to", 0, "the last tick to replay (default: the journal's last)")
	digests := flags.Bool("digests", false, "print the digest after every tick")

	if err := flags.Parse(args); err != nil {
		return err //nolint:wrapcheck // the flag package has already printed it
	}

	switch {
	case flags.NArg() > 0:
		return fmt.Errorf("replay: unexpected argument %q", flags.Arg(0))
	case *dir == "":
		return errors.New("replay: --journal is required")
	}

	if _, err := os.Stat(*dir); err != nil {
		return fmt.Errorf("replay: the journal directory: %w", err)
	}

	// The journal's genesis is in the host.json beside it. A shard built with another is refused.
	saved, hasMeta, err := readMeta(*dir)
	if err != nil {
		return err
	}

	genesis := opts.Genesis
	if hasMeta {
		genesis = time.Unix(0, saved.Genesis).UTC()
	}

	shard, catalog, err := build(&opts, genesis, mods)
	if err != nil {
		return err
	}

	// Its own storage, which locks the directory: a journal is not replayed under a host that is
	// writing it.
	storage, err := journal.NewFileStorage(*dir)
	if errors.Is(err, journal.ErrLocked) {
		return fmt.Errorf("replay: %w (%s): stop the shard, or replay a copy of the directory: %w",
			ErrJournalInUse, *dir, err)
	}

	if err != nil {
		return fmt.Errorf("replay: open the journal directory: %w", err)
	}

	log, err := journal.Open(storage, journal.Options{
		Catalog:      catalog,
		Lock:         opts.Lock,
		Shard:        opts.shardOptions(genesis),
		ModuleConfig: opts.ModuleConfig,
		// "replay ok" means every tick was checked against the log. A record another build wrote
		// cannot be, so it is refused here, where a recovery would run it unchecked.
		Strict: true,
	})
	if err != nil {
		return errors.Join(fmt.Errorf("replay: open the journal: %w", err), storage.Close())
	}

	err = replay(stdout, log, shard, *dir, cardinal.TickNum(*from), cardinal.TickNum(*to), *digests)

	return errors.Join(err, log.Close(context.Background()))
}

// replay replays a range of a journal and prints what it found.
func replay(
	stdout io.Writer, log *journal.Journal, shard *cardinal.Shard, dir string, from, to cardinal.TickNum, digests bool,
) error {
	first, last, err := log.Range(context.Background())
	if errors.Is(err, journal.ErrEmpty) {
		fmt.Fprintf(stdout, "replay ok journal=%s ticks=0\n", dir)

		return nil
	}

	if err != nil {
		return fmt.Errorf("replay: read the journal's range: %w", err)
	}

	if from == 0 {
		from = first
	}

	if to == 0 {
		to = last
	}

	var (
		ticks  uint64
		digest uint64
	)

	err = log.Replay(shard, from, to, func(res cardinal.TickResult) {
		ticks++
		digest = res.Digest

		if digests {
			fmt.Fprintf(stdout, "tick=%d digest=%016x\n", res.Tick, res.Digest)
		}
	})

	if diverged, ok := errors.AsType[*journal.DivergenceError](err); ok {
		fmt.Fprintf(stdout, "divergence tick=%d want=%016x got=%016x reason=%q\n",
			diverged.Tick, diverged.Want, diverged.Got, divergenceReason(diverged))
		// The diverging tick was run, and is not counted among the ticks that reproduced.
		fmt.Fprintf(stdout, "replay diverged journal=%s from=%d to=%d ticks=%d first_divergence=%d\n",
			dir, from, to, ticks-min(ticks, 1), diverged.Tick)

		return err //nolint:wrapcheck // the caller reads the divergence off it
	}

	// The log's last record is of a tick the process stopped in, and the tick aborts: the log says
	// nothing about how it ended, so there is nothing to diverge from. Every tick before it was
	// reproduced, and that is the answer.
	if errors.Is(err, journal.ErrOpenTail) {
		// The shard stands at the last tick that committed.
		reproduced := shard.TickNum()

		fmt.Fprintf(stdout, "open tail tick=%d reason=%q\n", reproduced+1, err.Error())

		if ticks == 0 {
			fmt.Fprintf(stdout, "replay ok journal=%s ticks=0\n", dir)

			return nil
		}

		to, err = reproduced, nil
	}

	if err != nil {
		return fmt.Errorf("replay: ticks %d to %d (the journal holds %d to %d): %w", from, to, first, last, err)
	}

	fmt.Fprintf(stdout, "replay ok journal=%s from=%d to=%d ticks=%d digest=%016x\n", dir, from, to, ticks, digest)

	return nil
}

func divergenceReason(e *journal.DivergenceError) string {
	if e.Abort != nil {
		return e.Reason + ": " + e.Abort.Error()
	}

	return e.Reason
}

// -------------------------------------------------------------------------------------------------
// schedule
// -------------------------------------------------------------------------------------------------

// scheduleJSON is what `schedule --json` prints. Its field order is the output's.
type scheduleJSON struct {
	TickRate int          `json:"tick_rate"`
	Stages   []string     `json:"stages"`
	Init     []systemJSON `json:"init"`
	Systems  []systemJSON `json:"systems"`
}

type systemJSON struct {
	Name     string   `json:"name"`
	Module   string   `json:"module"`
	Stage    string   `json:"stage"`
	Wave     int      `json:"wave"`
	Reads    []string `json:"reads"`
	Writes   []string `json:"writes"`
	Sends    []string `json:"sends"`
	Receives []string `json:"receives"`
	Commands []string `json:"commands"`
	// Durable names the commands among Commands that the game declared durable
	// (cardinal.Durable): their replies wait for the journal. Left out when there are none.
	Durable   []string `json:"durable,omitempty"`
	Emits     []string `json:"emits"`
	Pushes    []string `json:"pushes"`
	Drains    []string `json:"drains"`
	Posts     []string `json:"posts"`
	Resources []string `json:"resources"`
	Entities  bool     `json:"entities"`
	Reset     bool     `json:"reset"`
}

func scheduleMode(args []string, stdout, stderr io.Writer, opts Options, mods []cardinal.ModuleDef) error {
	flags := flag.NewFlagSet("schedule", flag.ContinueOnError)
	flags.SetOutput(stderr)

	asJSON := flags.Bool("json", false, "print the schedule as JSON")

	if err := flags.Parse(args); err != nil {
		return err //nolint:wrapcheck // the flag package has already printed it
	}

	if flags.NArg() > 0 {
		return fmt.Errorf("schedule: unexpected argument %q", flags.Arg(0))
	}

	shard, _, err := build(&opts, opts.Genesis, mods)
	if err != nil {
		return err
	}

	out := scheduleJSON{
		TickRate: opts.TickRate,
		Stages:   make([]string, 0, len(opts.Stages)),
		Init:     describeSystems(shard.InitSchedule(), nil),
		Systems:  describeSystems(shard.Schedule(), durableCommands(shard.Schema())),
	}

	for _, stage := range opts.Stages {
		out.Stages = append(out.Stages, string(stage))
	}

	if *asJSON {
		data, err := json.MarshalIndent(out, "", "  ")
		if err != nil {
			return fmt.Errorf("schedule: encode: %w", err)
		}

		fmt.Fprintf(stdout, "%s\n", data)

		return nil
	}

	printSchedule(stdout, "init", out.Init)
	printSchedule(stdout, "tick", out.Systems)

	return nil
}

// durableCommands returns the wire names of the commands the game declared durable.
func durableCommands(schema []cardinal.SchemaEntry) map[string]bool {
	out := map[string]bool{}

	for i := range schema {
		if schema[i].Kind == cardinal.KindCommand && schema[i].Durable {
			out[schema[i].Name] = true
		}
	}

	return out
}

func describeSystems(systems []cardinal.ScheduledSystem, durable map[string]bool) []systemJSON {
	list := func(names []string) []string {
		if names == nil {
			return []string{}
		}

		return names
	}

	out := make([]systemJSON, len(systems))
	for i := range systems {
		sys := &systems[i]
		out[i] = systemJSON{
			Name: sys.Name, Module: sys.Module, Stage: string(sys.Stage), Wave: sys.Wave,
			Reads: list(sys.Reads), Writes: list(sys.Writes), Sends: list(sys.Sends), Receives: list(sys.Recvs),
			Commands: list(sys.Commands), Emits: list(sys.Emits), Pushes: list(sys.Pushes), Drains: list(sys.Drains),
			Posts: list(sys.Posts), Resources: list(sys.Resources), Entities: sys.Entities, Reset: sys.Reset,
		}

		for _, name := range sys.Commands {
			if durable[name] {
				out[i].Durable = append(out[i].Durable, name)
			}
		}
	}

	return out
}

// printSchedule prints one line per system: its place, its stage, its wave, its name, and what it
// touches.
func printSchedule(stdout io.Writer, phase string, systems []systemJSON) {
	for i := range systems {
		sys := &systems[i]

		stage := sys.Stage
		if stage == "" {
			stage = "-"
		}

		fmt.Fprintf(stdout, "%s %3d stage=%s wave=%d %s", phase, i, stage, sys.Wave, sys.Name)

		for _, access := range []struct {
			label string
			names []string
		}{
			{"reads", sys.Reads}, {"writes", sys.Writes}, {"sends", sys.Sends}, {"receives", sys.Receives},
			{"commands", sys.Commands}, {"durable", sys.Durable}, {"emits", sys.Emits}, {"pushes", sys.Pushes},
			{"drains", sys.Drains}, {"posts", sys.Posts}, {"resources", sys.Resources},
		} {
			if len(access.names) > 0 {
				fmt.Fprintf(stdout, " %s=%s", access.label, strings.Join(access.names, ","))
			}
		}

		if sys.Entities {
			fmt.Fprint(stdout, " entities")
		}

		if sys.Reset {
			fmt.Fprint(stdout, " reset")
		}

		fmt.Fprintln(stdout)
	}
}

// -------------------------------------------------------------------------------------------------
// version
// -------------------------------------------------------------------------------------------------

func versionMode(args []string, stdout, _ io.Writer, opts Options, mods []cardinal.ModuleDef) error {
	if len(args) > 0 {
		return fmt.Errorf("version: unexpected argument %q", args[0])
	}

	_, catalog, err := build(&opts, opts.Genesis, mods)
	if err != nil {
		return err
	}

	hash := catalog.SchemaHash()

	fmt.Fprintf(stdout, "protocol_epoch=%d\n", catalog.Epoch())
	fmt.Fprintf(stdout, "schema_hash=%x\n", hash)

	return nil
}
