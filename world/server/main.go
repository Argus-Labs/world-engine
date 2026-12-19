package server

import (
	"errors"
	"fmt"
	"io"
	"os"

	"github.com/goccy/go-json"

	"github.com/argus-labs/world-engine/world"
	"github.com/argus-labs/world-engine/world/wire"
)

// Exit codes of Main.
const (
	// ExitOK: the mode did what it was asked, and found nothing wrong.
	ExitOK = 0
	// ExitFailed: the shard started and halted on its own (e.g. panic or snapshot write failure).
	ExitFailed = 1
	// ExitUsage: the shard could not start as configured (bad args/env, invalid lock, crash-loop
	// refusal, or snapshot directory in use).
	ExitUsage = 2
)

const usage = `usage: <game> [--json | mode]

With no mode the game serves its shard, configured from the environment, until it is told to stop.

With --json it prints one ready event after the first tick and writes logs to stderr.

Modes:
  version
        Print the protocol epoch and the schema hash of this build.
`

// Main runs the game binary with the supplied options and game factory. With no arguments it calls
// [Run]. Main reads the command line and exits the process with one of the Exit codes.
func Main(opts Options, factory world.Factory) {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr, opts, factory))
}

// run is Main with explicit arguments and streams, returning the exit code.
func run(args []string, stdout, stderr io.Writer, opts Options, factory world.Factory) int {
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

		if err := runServer(opts, factory, out); err != nil {
			fmt.Fprintln(stderr, err)

			if isUsage(err) {
				return ExitUsage
			}

			return ExitFailed
		}

		return ExitOK
	}

	switch mode, rest := args[0], args[1:]; mode {
	case "version":
		if err := versionMode(rest, stdout, opts, factory); err != nil {
			fmt.Fprintln(stderr, err)

			return ExitUsage
		}

		return ExitOK
	case "help", "-h", "-help", "--help":
		fmt.Fprint(stdout, usage)

		return ExitOK
	default:
		fmt.Fprintf(stderr, "unknown mode %q\n\n%s", mode, usage)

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
	Snapshots  string `json:"snapshots"`
}

func (h *Server) reportReady(out serveOutput) error {
	report := readyEvent{
		Event: "ready", Project: h.opts.Project, Shard: h.opts.ShardID,
		Address: h.Addr().String(), TickRate: h.opts.TickRate, Snapshots: h.opts.SnapshotDir,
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

	command := "world inspect"
	if e.Management != DefaultManagementListen {
		command += " --url http://" + e.Management
	}

	_, err := fmt.Fprintln(w, "Debug ", command)

	return err
}

// errUsage marks an error of configuration or startup, as opposed to a shard that started and
// halted during execution.
var errUsage = errors.New("host: the shard cannot start as configured")

func isUsage(err error) bool {
	return errors.Is(err, errUsage)
}

// build creates an in-memory world and binds its schema for version mode.
func build(opts *Options, factory world.Factory) (*world.World, *wire.Catalog, error) {
	if opts.err != nil {
		return nil, nil, opts.err
	}

	if opts.Catalog == nil && opts.Lock == "" {
		return nil, nil, errMissingLock
	}

	if err := opts.checkTickRate(); err != nil {
		return nil, nil, err
	}

	if err := opts.checkOutbox(); err != nil {
		return nil, nil, err
	}

	return buildWorld(opts.worldOptions(opts.Genesis), opts, factory)
}

func versionMode(args []string, stdout io.Writer, opts Options, factory world.Factory) error {
	if len(args) > 0 {
		return fmt.Errorf("version: unexpected argument %q", args[0])
	}

	sim, catalog, err := build(&opts, factory)
	if err != nil {
		return err
	}
	defer func() { _ = sim.Close() }()

	hash := catalog.SchemaHash()

	fmt.Fprintf(stdout, "protocol_epoch=%d\n", catalog.Epoch())
	fmt.Fprintf(stdout, "schema_hash=%x\n", hash)

	return nil
}
