package server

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

	"github.com/argus-labs/world-engine/world"
	"github.com/argus-labs/world-engine/world/journal"
	"github.com/argus-labs/world-engine/world/wire"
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
	// ExitUnverified: a replay found nothing wrong and could not check everything: some ticks were
	// reconstructed, or written by another build, and none diverged. --allow-unverified makes it
	// ExitOK.
	ExitUnverified = 3
)

const usage = `usage: <game> [--json | mode]

With no mode the game serves its shard, configured from the environment, until it is told to stop.

With --json it prints one ready event after the first tick and writes logs to stderr.

Modes:
  replay --journal <dir> [--from N] [--to N] [--digests | --json] [--allow-unverified]
        Replay the ticks of a journal and check each against the outcome the journal records.
  schedule [--json]
        Print the order the shard runs its systems in.
  version
        Print the protocol epoch and the schema hash of this build.
`

// Main runs the game binary with the supplied options and modules. With no
// arguments it calls [Run]. Replay, schedule and version use the same configuration.
// Main reads the command line and exits the process with one of the Exit codes.
func Main(opts Options, mods ...world.ModuleDef) {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr, opts, mods))
}

// run is Main with explicit arguments and streams, returning the exit code.
func run(args []string, stdout, stderr io.Writer, opts Options, mods []world.ModuleDef) int {
	if len(args) == 0 || (len(args) == 1 && (args[0] == "--json" || args[0] == "-json")) {
		var out serveOutput

		switch {
		case len(args) > 0:
			out = serveOutput{ready: stdout, logs: stderr}
		case os.Getenv("WORLD_CLI_DEV") == "1":
			// world dev requests a terminal summary without passing arguments
			// to games that parse their own command line.
			out = serveOutput{ready: stderr, logs: stderr, dev: true}
		}

		if err := runServer(opts, mods, out); err != nil {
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
		err = replayMode(rest, stdout, stderr, opts, mods)
	case "schedule":
		err = scheduleMode(rest, stdout, stderr, opts, mods)
	case "version":
		err = versionMode(rest, stdout, stderr, opts, mods)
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
	case errors.Is(err, errUnverified):
		// So is this answer.
		return ExitUnverified
	case errors.Is(err, flag.ErrHelp):
		return ExitOK
	default:
		fmt.Fprintln(stderr, err)

		return ExitUsage
	}
}

// A zero serveOutput uses the normal logging destination. In JSON mode
// stdout belongs to the launcher, independently of logging format or level.
type serveOutput struct {
	ready, logs io.Writer
	dev         bool
}

type readyEvent struct {
	Event      string `json:"event"`
	Project    string `json:"project,omitempty"`
	Shard      string `json:"shard,omitempty"`
	Address    string `json:"address"`
	Management string `json:"management_address,omitempty"`
	TickRate   int    `json:"tick_rate"`
	Journal    string `json:"journal"`
}

func (h *Server) reportReady(out serveOutput) error {
	report := readyEvent{
		Event: "ready", Project: h.opts.Project, Shard: h.opts.ShardID,
		Address: h.Addr().String(), TickRate: h.opts.TickRate, Journal: h.opts.JournalDir,
	}
	if management := h.ManagementAddr(); management != nil {
		report.Management = management.String()
	}

	if out.dev {
		return report.print(out.ready, h.opts.Debug)
	}

	if err := json.NewEncoder(out.ready).Encode(report); err != nil {
		return fmt.Errorf("host: report shard readiness: %w", err)
	}

	return nil
}

func (e readyEvent) print(w io.Writer, debug bool) error {
	if _, err := fmt.Fprintf(w, "\nReady  %s  http://%s  (%d ticks/s)\n", e.Shard, e.Address, e.TickRate); err != nil {
		return err
	}

	if !debug || e.Management == "" {
		return nil
	}

	target := "--local"
	if e.Management != "127.0.0.1:5001" {
		target = "--url http://" + e.Management
	}

	_, err := fmt.Fprintln(w, "Debug  world debug inspect", target)

	return err
}

// errUsage marks an error of configuration, as opposed to a shard that started and then stopped.
var errUsage = errors.New("host: the shard cannot start as configured")

func isUsage(err error) bool {
	return errors.Is(err, errUsage)
}

// build creates an in-memory world and binds its schema for replay, schedule and version.
func build(opts *Options, genesis time.Time, mods []world.ModuleDef) (*world.World, *wire.Catalog, error) {
	if opts.err != nil {
		return nil, nil, opts.err
	}

	if opts.Lock == "" {
		return nil, nil, errMissingLock
	}

	if err := opts.checkTickRate(); err != nil {
		return nil, nil, err
	}

	if err := opts.checkOutbox(); err != nil {
		return nil, nil, err
	}

	return buildWorld(opts.worldOptions(genesis), opts, mods)
}

// buildWorld applies the same manifest and protocol checks in every mode.
// Serving also supplies its logger and observer through the simulation options.
func buildWorld(config world.Options, opts *Options, mods []world.ModuleDef) (*world.World, *wire.Catalog, error) {
	sim, err := world.NewWithOptions(config, mods...)
	if err != nil {
		return nil, nil, fmt.Errorf("host: build the shard: %w", err)
	}

	catalog, err := wire.BindText(sim.Schema(), opts.Lock, opts.Codecs...)
	if err != nil {
		return nil, nil, fmt.Errorf("host: the shard's schema does not match its wire lock: %w", err)
	}

	return sim, catalog, nil
}

// -------------------------------------------------------------------------------------------------
// replay
// -------------------------------------------------------------------------------------------------

func replayMode(args []string, stdout, stderr io.Writer, opts Options, mods []world.ModuleDef) error {
	flags := flag.NewFlagSet("replay", flag.ContinueOnError)
	flags.SetOutput(stderr)

	dir := flags.String("journal", "", "the journal directory (required)")
	from := flags.Uint64("from", 0, "the first tick to replay (default: the oldest the journal can)")
	to := flags.Uint64("to", 0, "the last tick to replay (default: the journal's last)")
	digests := flags.Bool("digests", false, "print the digest after every tick")
	asJSON := flags.Bool("json", false, "print the result as one JSON object instead of lines")
	allow := flags.Bool("allow-unverified", false,
		"exit with 0 when ticks were reconstructed or written by another build and none diverged")

	if err := flags.Parse(args); err != nil {
		return err //nolint:wrapcheck // the flag package has already printed it
	}

	switch {
	case flags.NArg() > 0:
		return fmt.Errorf("replay: unexpected argument %q", flags.Arg(0))
	case *dir == "":
		return errors.New("replay: --journal is required")
	case *digests && *asJSON:
		return errors.New("replay: --digests and --json do not go together")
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

	sim, catalog, err := build(&opts, genesis, mods)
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

	// Ticks another build logged are replayed, and counted as unverified.
	version, err := simVersion(&opts, sim)
	if err != nil {
		return errors.Join(err, storage.Close())
	}

	log, err := journal.Open(storage, journal.Options{
		Catalog:      catalog,
		Lock:         opts.Lock,
		World:        opts.worldOptions(genesis),
		ModuleConfig: opts.moduleConfig(),
		SimVersion:   version,
	})
	if err != nil {
		return errors.Join(fmt.Errorf("replay: open the journal: %w", err), storage.Close())
	}

	out := replayOutput{stdout: stdout, digests: *digests, json: *asJSON, allowUnverified: *allow}
	err = replay(out, log, sim, *dir, world.TickNum(*from), world.TickNum(*to))

	return errors.Join(err, log.Close(context.Background()))
}

// errUnverified is what a replay returns when it found nothing wrong and could not check every
// tick: Main exits with ExitUnverified. The answer is on stdout already.
var errUnverified = errors.New("replay: some ticks could not be checked")

// replayOutput is where a replay prints and how.
type replayOutput struct {
	stdout io.Writer
	// digests prints a line per tick; json prints one object at the end and nothing else.
	digests bool
	json    bool
	// allowUnverified makes a replay that checked less than every tick succeed.
	allowUnverified bool
}

// replayJSON is what `replay --json` prints. Its field order is the output's.
type replayJSON struct {
	// Result is "ok", "unverified" or "diverged".
	Result  string `json:"result"`
	Journal string `json:"journal"`
	From    uint64 `json:"from"`
	To      uint64 `json:"to"`
	// Ticks counts the ticks that reproduced, and the three counts after it say how each was
	// checked.
	Ticks         int `json:"ticks"`
	Verified      int `json:"verified"`
	Reconstructed int `json:"reconstructed"`
	Unverified    int `json:"unverified"`
	// Digest is the last reproduced tick's, empty when there is none.
	Digest     string          `json:"digest,omitempty"`
	OpenTail   *openTailJSON   `json:"open_tail,omitempty"`
	Divergence *divergenceJSON `json:"divergence,omitempty"`
}

type openTailJSON struct {
	Tick   uint64 `json:"tick"`
	Reason string `json:"reason"`
}

type divergenceJSON struct {
	Tick   uint64 `json:"tick"`
	Want   string `json:"want"`
	Got    string `json:"got"`
	Reason string `json:"reason"`
}

// openTailReason is what the open tail line says of the journal's last tick when it has no outcome.
const openTailReason = "the journal ends before the tick's outcome: the process that wrote it " +
	"stopped in the tick or is running it, and the replay could not check it"

// replay replays a range of a journal and prints what it found. It returns errUnverified when the
// replay checked less than every tick and nothing diverged, unless that is allowed.
func replay(
	out replayOutput, log *journal.Journal, sim *world.World, dir string, from, to world.TickNum,
) error {
	first, last, err := log.Range(context.Background())
	if errors.Is(err, journal.ErrEmpty) {
		return out.summary(&replayJSON{Result: "ok", Journal: dir})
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

	// The digest of the last tick that reproduced: a divergence hands its tick to onTick too.
	var (
		lastTick       world.TickNum
		digest, before uint64
	)

	audit, err := log.Audit(sim, from, to, func(res world.TickResult) {
		lastTick, before, digest = res.Tick, digest, res.Digest

		if out.digests {
			fmt.Fprintf(out.stdout, "tick=%d digest=%016x\n", res.Tick, res.Digest)
		}
	})

	result := &replayJSON{
		Journal: dir, From: uint64(from), To: uint64(to), Ticks: audit.Ticks(),
		Verified: audit.Verified, Reconstructed: audit.Reconstructed, Unverified: audit.Unverified,
	}

	if audit.OpenTail != 0 {
		result.OpenTail = &openTailJSON{Tick: uint64(audit.OpenTail), Reason: openTailReason}
	}

	// The log's last tick aborts in the replay, and the log does not say how it ended: there is
	// nothing to diverge from, and nothing to check the tick against. The range ends at the tick
	// before it, the last that reproduced, and the replay is unverified.
	if errors.Is(err, journal.ErrOpenTail) {
		result.To = uint64(sim.TickNum())
		result.OpenTail = &openTailJSON{Tick: uint64(audit.OpenTail), Reason: err.Error()}
		err = nil
	}

	diverged, ok := errors.AsType[*journal.DivergenceError](err)
	if ok && diverged.Tick == lastTick {
		digest = before
	}

	if audit.Ticks() > 0 {
		result.Digest = fmt.Sprintf("%016x", digest)
	}

	if ok {
		result.Result = "diverged"
		result.Divergence = &divergenceJSON{
			Tick: uint64(diverged.Tick), Want: fmt.Sprintf("%016x", diverged.Want),
			Got: fmt.Sprintf("%016x", diverged.Got), Reason: divergenceReason(diverged),
		}

		return errors.Join(out.summary(result), err)
	}

	if err != nil {
		return fmt.Errorf("replay: ticks %d to %d (the journal holds %d to %d): %w", from, to, first, last, err)
	}

	result.Result = "ok"
	if audit.Reconstructed > 0 || audit.Unverified > 0 || result.OpenTail != nil {
		result.Result = "unverified"
	}

	if err := out.summary(result); err != nil {
		return err
	}

	if result.Result != "ok" && !out.allowUnverified {
		return errUnverified
	}

	return nil
}

// summary prints what a replay found: the open tail and the divergence lines and the summary, or
// the JSON object.
func (out replayOutput) summary(r *replayJSON) error {
	if out.json {
		data, err := json.Marshal(r)
		if err != nil {
			return fmt.Errorf("replay: encode: %w", err)
		}

		fmt.Fprintf(out.stdout, "%s\n", data)

		return nil
	}

	if r.OpenTail != nil {
		fmt.Fprintf(out.stdout, "open tail tick=%d reason=%q\n", r.OpenTail.Tick, r.OpenTail.Reason)
	}

	counts := fmt.Sprintf("ticks=%d verified=%d reconstructed=%d unverified=%d",
		r.Ticks, r.Verified, r.Reconstructed, r.Unverified)

	switch {
	case r.Divergence != nil:
		d := r.Divergence
		fmt.Fprintf(out.stdout, "divergence tick=%d want=%s got=%s reason=%q\n", d.Tick, d.Want, d.Got, d.Reason)
		fmt.Fprintf(out.stdout, "replay diverged journal=%s from=%d to=%d %s first_divergence=%d\n",
			r.Journal, r.From, r.To, counts, d.Tick)
	case r.Ticks == 0:
		fmt.Fprintf(out.stdout, "replay %s journal=%s ticks=0\n", r.Result, r.Journal)
	default:
		fmt.Fprintf(out.stdout, "replay %s journal=%s from=%d to=%d %s digest=%s\n",
			r.Result, r.Journal, r.From, r.To, counts, r.Digest)
	}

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
	Name      string   `json:"name"`
	Module    string   `json:"module"`
	Stage     string   `json:"stage"`
	Wave      int      `json:"wave"`
	Reads     []string `json:"reads"`
	Writes    []string `json:"writes"`
	Sends     []string `json:"sends"`
	Receives  []string `json:"receives"`
	Commands  []string `json:"commands"`
	Emits     []string `json:"emits"`
	Pushes    []string `json:"pushes"`
	Drains    []string `json:"drains"`
	Posts     []string `json:"posts"`
	Resources []string `json:"resources"`
	Entities  bool     `json:"entities"`
	Reset     bool     `json:"reset"`
}

func scheduleMode(args []string, stdout, stderr io.Writer, opts Options, mods []world.ModuleDef) error {
	flags := flag.NewFlagSet("schedule", flag.ContinueOnError)
	flags.SetOutput(stderr)

	asJSON := flags.Bool("json", false, "print the schedule as JSON")

	if err := flags.Parse(args); err != nil {
		return err //nolint:wrapcheck // the flag package has already printed it
	}

	if flags.NArg() > 0 {
		return fmt.Errorf("schedule: unexpected argument %q", flags.Arg(0))
	}

	sim, _, err := build(&opts, opts.Genesis, mods)
	if err != nil {
		return err
	}

	out := scheduleJSON{
		TickRate: opts.TickRate,
		Stages:   make([]string, 0, len(opts.Stages)),
		Init:     describeSystems(sim.InitSchedule()),
		Systems:  describeSystems(sim.Schedule()),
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

func describeSystems(systems []world.ScheduledSystem) []systemJSON {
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
			{"commands", sys.Commands}, {"emits", sys.Emits}, {"pushes", sys.Pushes}, {"drains", sys.Drains},
			{"posts", sys.Posts}, {"resources", sys.Resources},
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

func versionMode(args []string, stdout, _ io.Writer, opts Options, mods []world.ModuleDef) error {
	if len(args) > 0 {
		return fmt.Errorf("version: unexpected argument %q", args[0])
	}

	sim, catalog, err := build(&opts, opts.Genesis, mods)
	if err != nil {
		return err
	}

	version, err := simVersion(&opts, sim)
	if err != nil {
		return err
	}

	hash := catalog.SchemaHash()

	fmt.Fprintf(stdout, "protocol_epoch=%d\n", catalog.Epoch())
	fmt.Fprintf(stdout, "schema_hash=%x\n", hash)
	fmt.Fprintf(stdout, "sim_version=%x\n", version)

	return nil
}
