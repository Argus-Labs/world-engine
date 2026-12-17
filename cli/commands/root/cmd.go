package root

import (
	"context"
	"os"
	"runtime/debug"

	"github.com/alecthomas/kong"

	"github.com/argus-labs/world-engine/cli/commands/debugger"
	"github.com/argus-labs/world-engine/cli/commands/gen"
	"github.com/argus-labs/world-engine/cli/commands/replay"
	"github.com/argus-labs/world-engine/cli/commands/schedule"
	"github.com/argus-labs/world-engine/cli/commands/vet"
	"github.com/argus-labs/world-engine/cli/internal/dependency"
	"github.com/argus-labs/world-engine/cli/internal/docker"
	"github.com/argus-labs/world-engine/cli/internal/docker/service"
	"github.com/argus-labs/world-engine/cli/internal/local"
	"github.com/argus-labs/world-engine/cli/internal/logger"
	"github.com/argus-labs/world-engine/cli/internal/worldtoml"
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
	Setup SetupCmd `cmd:"" group:"Develop" help:"Create a game with optional client bindings"`
	Dev   DevCmd   `cmd:"" group:"Develop" help:"Run one shard locally, optionally restarting on save with --watch"`
	Gen   gen.Cmd  `cmd:"" group:"Develop" help:"Update wire locks, Go codecs, protobuf files and client bindings"`
	Check CheckCmd `cmd:"" group:"Develop" help:"Check generation, build shards, run tests and enforce determinism rules"`

	Live debugger.Cmd `embed:"" group:"Live (world dev by default)"`

	Schedule schedule.Cmd `cmd:"" group:"Analyze" help:"Show system order and data access"`
	Replay   replay.Cmd   `cmd:"" group:"Analyze" help:"Verify a local journal or a stopped Docker shard"`
	Vet      vet.Cmd      `cmd:"" group:"Analyze" help:"Analyze simulation code for determinism violations"`

	Start  StartCmd  `cmd:"" group:"Docker" help:"Run the whole project until interrupted"`
	Status StatusCmd `cmd:"" group:"Docker" help:"Show shard readiness and container state"`
	Logs   LogsCmd   `cmd:"" group:"Docker" help:"Read shard or service logs"`
	Reload ReloadCmd `cmd:"" group:"Docker" help:"Rebuild running shards, keeping state by default"`
	Stop   StopCmd   `cmd:"" group:"Docker" help:"Stop containers and keep data"`
	Purge  PurgeCmd  `cmd:"" group:"Docker" help:"Delete containers and all local Docker data for this project"`
	Build  BuildCmd  `cmd:"" group:"Docker" help:"Build shard images without starting containers"`

	// Keep the original command paths and Docker default for existing scripts.
	Debug debugger.Cmd `cmd:"" hidden:"" aliases:"db" group:"Docker" set:"legacyDebug=true" help:"Control Docker shards or use --local for world dev"`

	Doctor  DoctorCmd        `cmd:"" group:"Tools" help:"Check local dependencies"`
	Docs    DocsCmd          `cmd:"" group:"Tools" help:"Print the documentation link"`
	Version kong.VersionFlag `                     help:"Print the CLI version"`
	Verbose bool             `                     help:"Write diagnostic logs to stderr" short:"v"`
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
	if err := dependency.Check(ctx, opts.deps...); err != nil {
		return err
	}

	dir, err := worldtoml.ProjectDir("")
	if err != nil {
		return err
	}

	return docker.WithClient(dir, opts.debug, &docker.ClientOptions{Logger: logger.Slog()},
		func(cfg *service.Config, dc *docker.Client) error {
			worldtoml.WarnUnknownKeys(os.Stderr, cfg.WorldToml.UnknownKeys)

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
