package root

import (
	"context"
	"maps"
	"slices"

	"github.com/rotisserie/eris"

	"github.com/argus-labs/world-engine/cli/internal/dependency"
	"github.com/argus-labs/world-engine/cli/internal/telemetry"
	"github.com/argus-labs/world-engine/cli/internal/tui/component/phasebox"
	"github.com/argus-labs/world-engine/cli/pkg/docker"
	"github.com/argus-labs/world-engine/cli/pkg/docker/service"
	"github.com/argus-labs/world-engine/cli/pkg/local"
)

// BuildCmd builds Cardinal shard images without starting any containers.
// Hidden from `world -h` because it exists for deployment CI, not interactive
// use — `world start` is the supported user flow.
type BuildCmd struct {
	Debug    bool              `default:"true" help:"Enable debug mode"                                                                          negatable:""`
	Shard    string            `               help:"Build only the specified shard ID (defaults to all shards in world.toml)"`
	Progress phasebox.Progress `default:"tty"  help:"How to show progress: tty (live box) or plain (one line per finished section, for CI logs)"              enum:"tty,plain"`
	LDFlags  string            `               help:"Flags passed to go build -ldflags for every shard image (e.g. -X main.version=v1.2.3)"                                    name:"ldflags"`
}

func (c *BuildCmd) Run(ctx context.Context) error {
	telemetry.PosthogCaptureEvent("build-cardinal-command", map[string]any{
		"debug": c.Debug,
		"shard": c.Shard,
	})

	return withWorldRuntime(ctx, worldRuntimeOpts{
		deps:  []dependency.Dependency{dependency.Go, dependency.Git, dependency.Docker, dependency.DockerDaemon},
		debug: c.Debug,
	}, func(_ *local.Runtime, cfg *service.Config, dockerClient *docker.Client) error {
		var dockerServices []service.Service
		if c.Shard != "" {
			dockerServices = service.ShardBuildServices(cfg, c.Shard)
			if len(dockerServices) == 0 {
				return eris.Errorf("shard %q not found in world.toml", c.Shard)
			}
		} else {
			dockerServices = append(service.ShardBuildServices(cfg), service.SourceGameServices(cfg)...)
		}

		if !slices.ContainsFunc(dockerServices, docker.IsCardinalService) {
			return eris.New("no Cardinal shards found in this project")
		}

		dash := phasebox.Start(ctx, c.Progress)
		defer dash.Complete()

		return buildShards(ctx, dash, dockerClient, withLDFlags(dockerServices, c.LDFlags))
	})
}

// withLDFlags returns services with ldflags set as every Cardinal service's linker flags build arg.
// It copies each BuildArgs map so the caller's services are left unchanged.
func withLDFlags(services []service.Service, ldflags string) []service.Service {
	if ldflags == "" {
		return services
	}

	out := slices.Clone(services)
	for i := range out {
		if !docker.IsCardinalService(out[i]) {
			continue
		}

		args := maps.Clone(out[i].BuildArgs)
		if args == nil {
			args = make(map[string]string, 1)
		}

		args[service.LDFlagsBuildArg] = ldflags
		out[i].BuildArgs = args
	}

	return out
}

// buildShards pulls build dependencies then builds every shard image. BuildKit
// needs the FROM images already cached, so the pull must precede the build —
// on a cold Docker cache the build otherwise fails with "no active sessions".
// Only Cardinal/source-built services get pulled, so NATS/image-kind platform
// services are never pre-pulled by the CI-only build command.
func buildShards(
	ctx context.Context,
	dash *phasebox.Dashboard,
	b shardBuilder,
	dockerServices []service.Service,
) error {
	buildServices := slices.DeleteFunc(slices.Clone(dockerServices), func(s service.Service) bool {
		return !docker.IsCardinalService(s)
	})
	if err := pullBuildDeps(ctx, dash, b, buildServices); err != nil {
		return err
	}

	if err := buildShardImages(dash.Open("Build"), b, dockerServices); err != nil {
		return eris.Wrap(err, "Failed to build Cardinal images")
	}

	return nil
}
