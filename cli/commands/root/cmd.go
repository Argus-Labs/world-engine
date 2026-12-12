package root

import (
	"context"
	"os"
	"runtime/debug"

	"github.com/alecthomas/kong"
	"github.com/rotisserie/eris"

	"github.com/argus-labs/world-engine/cli/commands/debugger"
	"github.com/argus-labs/world-engine/cli/commands/gen"
	"github.com/argus-labs/world-engine/cli/commands/mcp"
	"github.com/argus-labs/world-engine/cli/commands/replay"
	"github.com/argus-labs/world-engine/cli/commands/schedule"
	"github.com/argus-labs/world-engine/cli/commands/vet"
	"github.com/argus-labs/world-engine/cli/internal/dependency"
	"github.com/argus-labs/world-engine/cli/internal/logger"
	"github.com/argus-labs/world-engine/cli/pkg/docker"
	"github.com/argus-labs/world-engine/cli/pkg/docker/service"
	"github.com/argus-labs/world-engine/cli/pkg/local"
)

// These variables are overridden by ldflags during build.
// Example:
// go build -ldflags "-X github.com/argus-labs/world-engine/cli/commands/root.PosthogAPIKey=<POSTHOG_API_KEY> -X github.com/argus-labs/world-engine/cli/commands/root.SentryDsn=<SENTRY_DSN> -X github.com/argus-labs/world-engine/cli/commands/root.AppVersion=<VERSION>"
//
//nolint:gochecknoglobals // Only used for ldflags
var (
	PosthogAPIKey string
	SentryDsn     string
	AppVersion    string
)

type Cmd struct {
	Setup    *SetupCmd        `cmd:"" group:"Getting Started:"   help:"Setup a new World Engine project"`
	Docs     *DocsCmd         `cmd:"" group:"Getting Started:"   help:"Open the World CLI documentation"`
	Doctor   *DoctorCmd       `cmd:"" group:"Getting Started:"   help:"Check your development environment"`
	Start    *StartCmd        `cmd:"" group:"Cardinal Commands:" help:"Launch your Cardinal game environment"`
	Stop     *StopCmd         `cmd:"" group:"Cardinal Commands:" help:"Gracefully shut down your Cardinal game environment"`
	Purge    *PurgeCmd        `cmd:"" group:"Cardinal Commands:" help:"Reset your Cardinal game shard to a clean state by removing all data and containers"`
	Reload   *ReloadCmd       `cmd:"" group:"Cardinal Commands:" help:"Rebuild and roll Cardinal shards in the running world"`
	Logs     *LogsCmd         `cmd:"" group:"Cardinal Commands:" help:"View and tail logs for shards + platform components"`
	Gen      *gen.Cmd         `cmd:"" group:"Cardinal Commands:" help:"Generate cardinal.lock, Go codecs and a .proto file from a shard's Go types"`
	Vet      *vet.Cmd         `cmd:"" group:"Cardinal Commands:" help:"Run the named determinism checks over a game's simulation packages (a clean run is not proof of replay)"`
	Replay   *replay.Cmd      `cmd:"" group:"Cardinal Commands:" help:"Replay a shard's journal, say how each tick was checked, and report the first that does not reproduce"`
	Schedule *schedule.Cmd    `cmd:"" group:"Cardinal Commands:" help:"Show a shard's stages, its systems in order, and what each reads and writes"`
	Debug    *debugger.Cmd    `cmd:"" group:"Debugger Commands:" help:"Debug commands for Cardinal shards"                                                                      aliases:"db"`
	Build    *BuildCmd        `cmd:""                            help:"Build Cardinal shard images without starting containers (CI use)"                                                     hidden:""`
	MCP      *mcp.Cmd         `cmd:""                            help:"MCP server for AI tools (internal)"                                                                                   hidden:""`
	Version  kong.VersionFlag `                                  help:"Show the version of the CLI"                                                                                                    name:"version"`
	Verbose  bool             `                                  help:"Enable World CLI Debug logs"                                                                                                                   short:"v"`
}

// GetEnv resolves runtime environment.
func (c *Cmd) GetEnv() string {
	if env := os.Getenv("WORLD_CLI_ENV"); env != "" {
		return env
	}

	if AppVersion != "" {
		return "PROD"
	}

	info, ok := debug.ReadBuildInfo()
	if !ok {
		return "unknown env"
	}

	if info.Main.Version == "(devel)" {
		return "LOCAL"
	}

	return "PROD"
}

// GetVersion resolves CLI version.
func (c *Cmd) GetVersion() string {
	if AppVersion != "" {
		return AppVersion
	}

	info, ok := debug.ReadBuildInfo()
	if !ok {
		return "unknown version"
	}

	if info.Main.Version == "(devel)" {
		return "v0.0.1-dev"
	}

	return info.Main.Version
}

type worldRuntimeOpts struct {
	deps           []dependency.Dependency
	debug          bool
	requireRunning bool
}

// withWorldRuntime checks CLI dependencies, resolves the working directory,
// opens a Docker client and local.Runtime on the project, optionally verifies
// the world is running, and runs fn.
func withWorldRuntime(
	ctx context.Context,
	opts worldRuntimeOpts,
	fn func(rt *local.Runtime, cfg *service.Config, dc *docker.Client) error,
) error {
	if err := dependency.Check(opts.deps...); err != nil {
		return err
	}

	cwd, err := os.Getwd()
	if err != nil {
		return eris.Wrap(err, "failed to get current directory")
	}

	return docker.WithClient(cwd, opts.debug, &docker.ClientOptions{Logger: logger.Slog()},
		func(cfg *service.Config, dc *docker.Client) error {
			rt := local.New(dc, cfg)
			if opts.requireRunning {
				if err := rt.EnsureRunning(ctx); err != nil {
					return err
				}
			}

			return fn(rt, cfg, dc)
		},
	)
}
