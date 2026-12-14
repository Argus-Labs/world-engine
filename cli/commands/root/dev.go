package root

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/argus-labs/world-engine/cli/internal/clierr"
	"github.com/argus-labs/world-engine/cli/internal/shardbin"
)

type DevCmd struct {
	Dir   string `help:"Project directory"                                  type:"path" placeholder:"DIR" short:"C"`
	Shard string `help:"Shard ID or main package (default: the only shard)"                                         arg:"" optional:""`

	Listen     string `help:"Player address"               default:"127.0.0.1:5000" env:"WORLD_LISTEN"`
	Management string `help:"Debug and management address" default:"127.0.0.1:5001" env:"WORLD_MANAGEMENT_LISTEN"`
	Debug      bool   `help:"Enable the debug service"     default:"true"           env:"WORLD_DEBUG"             negatable:""`

	Journal   string `help:"Journal directory (default: journal/<instance>)"                   env:"WORLD_JOURNAL_DIR" type:"path"`
	Ephemeral bool   `help:"Use a fresh temporary journal and remove it when the server stops"`
	JSON      bool   `help:"Print one JSON ready event on stdout and send logs to stderr"                                          name:"json"`
}

func (c *DevCmd) Run(ctx context.Context) (runErr error) {
	if c.Ephemeral && c.Journal != "" {
		return clierr.WithExitCode(
			errors.New("--ephemeral cannot be combined with --journal or WORLD_JOURNAL_DIR"),
			clierr.ExitUsage,
		)
	}

	target, err := shardbin.ResolveDev(c.Dir, c.Shard)
	if err != nil {
		return err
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
		journal = filepath.Join(c.Dir, "journal", target.Instance)
	}

	// A local game has no cluster collector unless the developer supplies one.
	if _, set := os.LookupEnv("OTEL_EXPORTER_OTLP_ENDPOINT"); !set {
		target.Env = append(target.Env, "OTEL_EXPORTER_OTLP_ENDPOINT=")
	}

	target.Env = append(target.Env, "WORLD_LISTEN="+c.Listen, "WORLD_MANAGEMENT_LISTEN="+c.Management,
		"WORLD_JOURNAL_DIR="+journal, fmt.Sprintf("WORLD_DEBUG=%t", c.Debug))
	if !c.JSON {
		fmt.Fprintf(os.Stderr, "%s  •  journal %s\n", target.Package, journal)

		if c.Debug && c.Management == "127.0.0.1:5001" {
			fmt.Fprintln(os.Stderr, "world debug pause --local")
		} else if c.Debug && !strings.HasSuffix(c.Management, ":0") {
			fmt.Fprintf(os.Stderr, "world debug pause --url http://%s\n", c.Management)
		}
	}

	return shardbin.Serve(ctx, target, os.Stdout, os.Stderr, c.JSON)
}
