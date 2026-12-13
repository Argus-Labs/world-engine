package root

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	pkgerrors "github.com/argus-labs/world-engine/cli/internal/errors"
	"github.com/argus-labs/world-engine/cli/internal/shardbin"
)

type DevCmd struct {
	Shard      string `arg:"" optional:"" help:"Shard ID or main package (default: the only shard)"`
	Listen     string `                   help:"Player address"                                     default:"127.0.0.1:5000" env:"WORLD_LISTEN"`
	Management string `                   help:"Debug and management address"                       default:"127.0.0.1:5001" env:"WORLD_MANAGEMENT_LISTEN"`
	Journal    string `                   help:"Journal directory (default: journal/<instance>)"                             env:"WORLD_JOURNAL_DIR"`
	Debug      bool   `                   help:"Enable the debug service"                           default:"true"           env:"WORLD_DEBUG"             negatable:""`
}

func (c *DevCmd) Run(ctx context.Context) error {
	target, err := shardbin.Resolve("", c.Shard)
	if err != nil {
		return err
	}

	journal := c.Journal
	if journal == "" {
		journal = filepath.Join("journal", target.Instance)
	}

	target.Env = append(target.Env, "WORLD_LISTEN="+c.Listen, "WORLD_MANAGEMENT_LISTEN="+c.Management,
		"WORLD_JOURNAL_DIR="+journal, fmt.Sprintf("WORLD_DEBUG=%t", c.Debug))
	fmt.Fprintf(os.Stderr, "%s  •  journal %s\n", target.Package, journal)

	if c.Debug && c.Management == "127.0.0.1:5001" {
		fmt.Fprintln(os.Stderr, "world debug pause --local")
	} else if c.Debug && !strings.HasSuffix(c.Management, ":0") {
		fmt.Fprintf(os.Stderr, "world debug pause --url http://%s\n", c.Management)
	}

	err = shardbin.Serve(ctx, target, os.Stdout, os.Stderr)
	// go run exits 1 on interrupt even when the shard stopped cleanly.
	if ctx.Err() != nil {
		return pkgerrors.WithExitCode(ctx.Err(), 130)
	}

	return err
}
