package root

import (
	"context"
	"errors"
	"fmt"
	"os"

	"github.com/argus-labs/world-engine/cli/internal/clierr"
	"github.com/argus-labs/world-engine/cli/internal/shardbin"
	"github.com/argus-labs/world-engine/cli/internal/worldtoml"
)

type DevCmd struct {
	Dir   string `help:"Project directory"                                  type:"path" placeholder:"DIR" short:"C"`
	Shard string `help:"Shard ID or main package (default: the only shard)"                                         arg:"" optional:""`

	Listen     string `help:"Player address"               default:"127.0.0.1:5000" env:"WORLD_LISTEN"`
	Management string `help:"Debug and management address" default:"127.0.0.1:5001" env:"WORLD_MANAGEMENT_LISTEN"`
	Debug      bool   `help:"Enable the debug service"     default:"true"           env:"WORLD_DEBUG"             negatable:""`

	Snapshots string `help:"Snapshot directory (default: snapshots/<instance>)"                           env:"WORLD_SNAPSHOT_DIR" type:"path" placeholder:"DIR"`
	Ephemeral bool   `help:"Use a fresh temporary snapshot directory and remove it when the server stops"`
	Watch     bool   `help:"Regenerate bindings and restart on Go edits with fresh temporary snapshots"                                                          short:"w"`
	JSON      bool   `help:"Print a JSON ready event per start on stdout and send logs to stderr"                                                                          name:"json"`
}

func (c *DevCmd) Run(ctx context.Context) (runErr error) {
	if (c.Watch || c.Ephemeral) && c.Snapshots != "" {
		return clierr.WithExitCode(
			errors.New("--watch and --ephemeral use temporary storage, remove --snapshots or WORLD_SNAPSHOT_DIR"),
			clierr.ExitUsage,
		)
	}

	target, err := shardbin.ResolveDev(c.Dir, c.Shard)
	if err != nil {
		return err
	}

	worldtoml.WarnUnknownKeys(os.Stderr, target.UnknownKeys)

	if c.Watch {
		return c.watch(ctx, target)
	}

	snapshots := c.Snapshots
	if c.Ephemeral {
		snapshots, err = os.MkdirTemp("", "world-dev-*")
		if err != nil {
			return fmt.Errorf("create temporary snapshot directory: %w", err)
		}

		defer func() {
			if err := os.RemoveAll(snapshots); err != nil {
				runErr = clierr.JoinFailures(runErr, fmt.Errorf("remove temporary snapshot directory: %w", err))
			}
		}()
	} else if snapshots == "" {
		snapshots = target.DevSnapshots()
	}

	return c.serve(ctx, target, snapshots, "")
}

func (c *DevCmd) serve(ctx context.Context, target shardbin.Target, snapshots, binary string) error {
	target.Env = append(target.Env, "WORLD_LISTEN="+c.Listen, "WORLD_MANAGEMENT_LISTEN="+c.Management,
		"WORLD_SNAPSHOT_DIR="+snapshots, fmt.Sprintf("WORLD_DEBUG=%t", c.Debug))
	if c.JSON {
		return shardbin.Serve(ctx, target, binary, os.Stdout, os.Stderr, true)
	}

	if _, set := os.LookupEnv("LOG_FORMAT"); !set {
		target.Env = append(target.Env, "LOG_FORMAT=pretty")
	}

	// Ask world.Main to announce its actual listeners after the first tick.
	// Custom entry points keep their own arguments and stdout.
	target.Env = append(target.Env, "WORLD_CLI_DEV=1")

	if !c.Watch && !c.Ephemeral {
		fmt.Fprintln(os.Stderr, "Snapshots", snapshots)
	}

	return shardbin.Serve(ctx, target, binary, os.Stdout, os.Stderr, false)
}
