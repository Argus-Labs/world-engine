package root

import (
	"context"

	"github.com/rotisserie/eris"

	"github.com/argus-labs/world-engine/cli/internal/dependency"
	"github.com/argus-labs/world-engine/cli/internal/docker"
	"github.com/argus-labs/world-engine/cli/internal/docker/service"
	"github.com/argus-labs/world-engine/cli/internal/local"
	"github.com/argus-labs/world-engine/cli/internal/printer"
	"github.com/argus-labs/world-engine/cli/internal/telemetry"
)

type PurgeCmd struct {
	Image bool `help:"Also remove the images world built for this project's shards and services. Images built before the framework was called World (label world-cli=cardinal) are not removed: run 'docker image prune -a --filter label=world-cli=cardinal' once."`
}

// Run removes the project's containers, volumes and network.
func (c *PurgeCmd) Run(ctx context.Context) error {
	telemetry.PosthogCaptureEvent("purge-world-command", map[string]any{
		"image": c.Image,
	})

	err := withWorldRuntime(ctx, worldRuntimeOpts{
		deps: []dependency.Dependency{dependency.Docker, dependency.DockerDaemon},
	}, func(rt *local.Runtime, cfg *service.Config, _ *docker.Client) error {
		return runSingleStep(
			ctx,
			cfg.WorldToml.Project,
			"purge",
			"Removing containers, volumes and network",
			"purged",
			func(ctx context.Context) error { return rt.Purge(ctx, c.Image, nil) },
		)
	})
	if err != nil {
		return eris.Wrap(err, "purge world")
	}

	printer.Notificationln("(all state wiped)")

	return nil
}
