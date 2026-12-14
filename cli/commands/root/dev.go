package root

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"

	"github.com/argus-labs/world-engine/cli/internal/clierr"
	"github.com/argus-labs/world-engine/cli/internal/shardbin"
)

type DevCmd struct {
	Dir   string `help:"Project directory"                                  type:"path" placeholder:"DIR" short:"C"`
	Shard string `help:"Shard ID or main package (default: the only shard)"                                         arg:"" optional:""`

	Listen     string `help:"Player address"               default:"127.0.0.1:5000" env:"WORLD_LISTEN"`
	Management string `help:"Debug and management address" default:"127.0.0.1:5001" env:"WORLD_MANAGEMENT_LISTEN"`
	Debug      bool   `help:"Enable the debug service"     default:"true"           env:"WORLD_DEBUG"             negatable:""`

	Journal   string `help:"Journal directory (default: journal/<instance>)"                            env:"WORLD_JOURNAL_DIR" type:"path"`
	Ephemeral bool   `help:"Use a fresh temporary journal and remove it when the server stops"`
	Watch     bool   `help:"Regenerate bindings and restart on Go edits with a fresh temporary journal"`
	JSON      bool   `help:"Print a JSON ready event per start on stdout and send logs to stderr"                                           name:"json"`
}

func (c *DevCmd) Run(ctx context.Context) (runErr error) {
	if (c.Watch || c.Ephemeral) && c.Journal != "" {
		return clierr.WithExitCode(
			errors.New("--watch and --ephemeral use temporary storage, remove --journal or WORLD_JOURNAL_DIR"),
			clierr.ExitUsage,
		)
	}

	target, err := shardbin.ResolveDev(c.Dir, c.Shard)
	if err != nil {
		return err
	}

	if c.Watch {
		return c.watch(ctx, target)
	}

	journal := c.Journal
	if c.Ephemeral {
		journal, err = os.MkdirTemp("", "world-dev-*")
		if err != nil {
			return fmt.Errorf("create temporary journal: %w", err)
		}

		defer func() {
			if err := os.RemoveAll(journal); err != nil {
				runErr = clierr.JoinFailures(runErr, fmt.Errorf("remove temporary journal: %w", err))
			}
		}()
	} else if journal == "" {
		journal = target.DevJournal()
	}

	return c.serve(ctx, target, journal, "")
}

func (c *DevCmd) serve(ctx context.Context, target shardbin.Target, journal, binary string) error {
	target.Env = append(target.Env, "WORLD_LISTEN="+c.Listen, "WORLD_MANAGEMENT_LISTEN="+c.Management,
		"WORLD_JOURNAL_DIR="+journal, fmt.Sprintf("WORLD_DEBUG=%t", c.Debug))
	if c.JSON {
		return shardbin.Serve(ctx, target, binary, os.Stdout, os.Stderr, true)
	}

	if _, set := os.LookupEnv("LOG_FORMAT"); !set {
		target.Env = append(target.Env, "LOG_FORMAT=pretty")
	}

	// An arbitrary main package may not implement server.Main's ready protocol.
	if target.Instance == "" {
		return shardbin.Serve(ctx, target, binary, os.Stdout, os.Stderr, false)
	}

	if !c.Watch && !c.Ephemeral {
		fmt.Fprintln(os.Stderr, "Journal ", journal)
	}

	// Read the same ready event as a launcher, so even port 0 and custom
	// listeners are reported accurately and only after the first tick.
	output := &devOutput{stdout: os.Stdout, status: os.Stderr, debug: c.Debug}

	err := shardbin.Serve(ctx, target, binary, output, os.Stderr, true)
	if len(output.pending) != 0 {
		_, _ = os.Stdout.Write(output.pending)
	}

	return err
}

// Preserve game output around the one line reserved for readiness. os/exec
// can split that line across writes or combine it with another message.
type devOutput struct {
	stdout, status io.Writer
	pending        []byte
	debug, ready   bool
}

func (o *devOutput) Write(p []byte) (int, error) {
	if o.ready {
		return o.stdout.Write(p)
	}

	n := len(p)

	o.pending = append(o.pending, p...)
	for len(o.pending) > 0 {
		end := bytes.IndexByte(o.pending, '\n')
		if !o.ready && end < 0 && len(o.pending) < 64*1024 {
			break
		}

		if end < 0 || o.ready {
			end = len(o.pending) - 1
		}

		line := o.pending[:end+1]

		o.pending = o.pending[end+1:]
		if !o.ready && o.report(line) {
			o.ready = true
		} else if _, err := o.stdout.Write(line); err != nil {
			return 0, err
		}
	}

	return n, nil
}

func (o *devOutput) report(line []byte) bool {
	var info struct {
		Event      string `json:"event"`
		Address    string `json:"address"`
		Shard      string `json:"shard"`
		Management string `json:"management_address"`
		TickRate   int    `json:"tick_rate"`
	}
	if json.Unmarshal(line, &info) != nil || info.Event != "ready" || info.Address == "" {
		return false
	}

	fmt.Fprintf(o.status, "\nReady  %s  http://%s  (%d ticks/s)\n", info.Shard, info.Address, info.TickRate)

	if o.debug && info.Management != "" {
		if info.Management == "127.0.0.1:5001" {
			fmt.Fprintln(o.status, "Debug  world debug inspect --local")
		} else {
			fmt.Fprintf(o.status, "Debug  world debug inspect --url http://%s\n", info.Management)
		}
	}

	return true
}
