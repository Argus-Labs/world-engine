package root

import (
	"context"
	"fmt"
	"time"

	"github.com/argus-labs/world-engine/cli/internal/clierr"
	"github.com/argus-labs/world-engine/cli/internal/dependency"
	"github.com/argus-labs/world-engine/cli/internal/docker"
	"github.com/argus-labs/world-engine/cli/internal/docker/service"
	"github.com/argus-labs/world-engine/cli/internal/local"
	"github.com/argus-labs/world-engine/cli/internal/telemetry"
	"github.com/argus-labs/world-engine/cli/internal/tui/component/phasebox"
)

// ReloadCmd rebuilds one or more World shards and recreates their containers
// in the running world. Inner-loop alternative to `world stop` + `world start`.
type ReloadCmd struct {
	Instances []string `arg:"" optional:"" help:"Instance IDs to reload; a pool reloads as a whole, so naming one instance restarts its siblings too. Defaults to every instance"`
	Debug     bool     `                   help:"Enable debug mode"                                                                                                               default:"true"  negatable:""`
	Purge     bool     `                   help:"Wipe instance state (its journal; JetStream snapshots on the first Cardinal) before reload"                                      default:"false" negatable:""`
}

func (c *ReloadCmd) Run(ctx context.Context) error {
	telemetry.PosthogCaptureEvent("reload-world-command", map[string]any{
		"instances": c.Instances,
	})

	return withWorldRuntime(ctx, worldRuntimeOpts{
		deps:           []dependency.Dependency{dependency.Git, dependency.Docker, dependency.DockerDaemon},
		debug:          c.Debug,
		requireRunning: true,
	}, func(rt *local.Runtime, cfg *service.Config, dockerClient *docker.Client) error {
		// Reload covers shards only; path-kind [[services]] rebuild on `world start`.
		return reloadShards(ctx, rt, dockerClient, cfg, c.Instances, c.Purge)
	})
}

// reloadShards builds the targeted shards and recreates their containers. Shared
// by `world reload` and the log picker's hotkeys. instanceIDs empty means every
// instance; purge wipes the targeted instances' state first.
func reloadShards(
	ctx context.Context,
	rt *local.Runtime,
	dockerClient *docker.Client,
	cfg *service.Config,
	instanceIDs []string,
	purge bool,
) error {
	targets, err := resolveReloadTargets(cfg, instanceIDs)
	if err != nil {
		return err
	}

	// This process does not serve the edge; the one that does built its routes from the
	// world.toml it started with, so refuse a layout it would misroute.
	if err := rt.CheckLayout(ctx); err != nil {
		return err
	}

	dockerServices := service.ShardBuildServices(cfg, targets.shardIDs...)

	// One dashboard spans every box this reload opens (Image Pull, Build,
	// optionally Purge, Shards) through a single bubbletea program, so
	// adjacent boxes can't visually merge across a program hand-off.
	dash := phasebox.Start(ctx, progressForTerminal())
	defer dash.Complete()

	if err := pullBuildDeps(ctx, dash, dockerClient, dockerServices); err != nil {
		return err
	}

	if err := buildShardImages(dash.Open("Build"), dockerClient, dockerServices); err != nil {
		return err
	}

	return deployShardImages(dash, rt, targets, purge)
}

// shardBuilder is the subset of docker.Client's pull + build API the build
// path uses. Defined as an interface so the build path can be unit-tested
// without a running daemon; *docker.Client satisfies it.
type shardBuilder interface {
	ImagesToPull(ctx context.Context, services []service.Service) ([]string, error)
	PullImages(ctx context.Context, services []service.Service, progress func(docker.Progress)) error
	BuildWorldImages(ctx context.Context, services []service.Service, progress func(docker.Progress)) error
}

// pullBuildDeps pulls any missing or :latest images required by services in one "Image Pull" box.
func pullBuildDeps(
	ctx context.Context,
	dash *phasebox.Dashboard,
	dockerClient shardBuilder,
	services []service.Service,
) error {
	// Dry-run first: everything cached (the common case on repeat runs) means
	// there's nothing to show — skip the box entirely instead of opening one
	// that collapses instantly to "0 image(s) pulled (0s)".
	toPull, err := dockerClient.ImagesToPull(ctx, services)
	if err != nil {
		return fmt.Errorf("inspect build dependency images: %w", err)
	}

	if len(toPull) == 0 {
		return nil
	}

	if err := dash.Run("Image Pull",
		func(ctx context.Context, sess phasebox.Session) error {
			// Pre-pull build dependencies: BuildKit needs the FROM image already
			// cached, or a fresh machine's first build fails with "no active sessions".
			return dockerClient.PullImages(ctx, services, phasebox.PullProgress(sess))
		},
		func(elapsed time.Duration) string {
			return fmt.Sprintf("%d image(s) pulled (%s)", len(toPull), elapsed.Round(time.Second))
		},
	); err != nil {
		return fmt.Errorf("pull build dependencies: %w", err)
	}

	return nil
}

// buildShardImages builds every shard image in box; run pullBuildDeps first.
func buildShardImages(box *phasebox.Box, dockerClient shardBuilder, dockerServices []service.Service) error {
	imageNames := docker.WorldBuildImageNames(dockerServices)

	return box.Run(
		func(ctx context.Context, sess phasebox.Session) error {
			return dockerClient.BuildWorldImages(ctx, dockerServices, phasebox.BuildProgress(sess, imageNames))
		},
		func(elapsed time.Duration) string {
			// Pooled instances share an image, so count images, not services.
			return fmt.Sprintf("%d image(s) built (%s)", len(imageNames), elapsed.Round(time.Second))
		},
	)
}

// deployShardImages recreates targets' containers on their already-built images:
// an optional "Purge" box, then the "Shards" deploy.
func deployShardImages(
	dash *phasebox.Dashboard,
	rt *local.Runtime,
	targets reloadTargets,
	purge bool,
) error {
	targetIDs := targets.shardIDs

	// Purge each shard independently. Redeploy still runs after purge errors so
	// a failed wipe does not leave the shard undeployed.
	var purgeErr error

	if purge {
		// Instances have separate state even when they share a shard.
		instancesByShard := make(map[string][]string, len(targetIDs))

		for _, instanceID := range targets.instanceIDs {
			shardID := targets.shardIDByInstanceID[instanceID]
			instancesByShard[shardID] = append(instancesByShard[shardID], instanceID)
		}

		purgeErr = dash.Run("Purge",
			func(ctx context.Context, sess phasebox.Session) error {
				var errs []error

				for _, shardID := range targetIDs {
					err := rt.PurgeShard(ctx, shardID, instancesByShard[shardID], func(step string) {
						sess.UpsertRow(shardID, shardID, step, phasebox.Active)
					})
					if err != nil {
						sess.Fail(shardID, shardID, err)
						errs = append(errs, err)

						continue
					}

					sess.UpsertRow(shardID, shardID, "", phasebox.Done)
				}

				return clierr.JoinFailures(errs...)
			},
			func(elapsed time.Duration) string {
				return fmt.Sprintf("purged %d shard(s) (%s)", len(targetIDs), elapsed.Round(time.Second))
			},
		)
	}

	// Always runs, even after a purge error, so a failed wipe never leaves a shard undeployed.
	// Readiness is checked on every reload, not just after a purge: a shard that compiles
	// but dies on startup would otherwise exit 0 with "reloaded 1 shard(s)". Skipped after a
	// failed purge, where the shard is expected to be in a bad state and the purge error is
	// the one worth reporting.
	shardsErr := dash.Run("Shards",
		func(ctx context.Context, sess phasebox.Session) error {
			return rollShards(ctx, sess, rt, targets, targetIDs, purgeErr == nil)
		},
		func(elapsed time.Duration) string {
			return fmt.Sprintf("reloaded %d shard(s) (%s)", len(targetIDs), elapsed.Round(time.Second))
		},
	)
	// Both halves' failures; a Ctrl+C'd half can't hide the other's.
	if purgeErr != nil {
		purgeErr = fmt.Errorf("purge shard state: %w", purgeErr)
	}

	return clierr.JoinFailures(purgeErr, shardsErr)
}

// shardRoller is the subset of *local.Runtime that rollShards drives: pruning
// orphaned shards, (re)deploying, and waiting for readiness. Defined as an
// interface so rollShards is unit-testable without a Docker daemon — a fake can
// record the instance IDs handed to WaitForShardsReady and return canned
// ready/expected counts.
type shardRoller interface {
	PruneOrphanedShards(ctx context.Context) error
	Deploy(ctx context.Context, opts local.DeployOpts) error
	WaitForShardsReady(ctx context.Context, instanceIDs []string, onProgress func(ready, expected int)) (int, int)
}

// rollShards recreates the targeted shards' containers, one dashboard row per shard.
func rollShards(
	ctx context.Context,
	sess phasebox.Session,
	rt shardRoller,
	targets reloadTargets,
	shardIDs []string,
	waitReady bool,
) error {
	// Reload only rolls its targets, so nothing else reconciles the instance set.
	if err := rt.PruneOrphanedShards(ctx); err != nil {
		return fmt.Errorf("prune orphaned shards: %w", err)
	}

	for _, id := range shardIDs {
		sess.UpsertRow(id, id, "recreating containers", phasebox.Active)
	}

	opts := local.DeployOpts{
		ShardIDs: shardIDs,
		OnResult: func(shardID string, err error) {
			if err != nil {
				sess.Fail(shardID, shardID, err)
				return
			}

			sess.UpsertRow(shardID, shardID, "", phasebox.Done)
		},
	}
	if err := rt.Deploy(ctx, opts); err != nil {
		return fmt.Errorf("deploy shards: %w", err)
	}

	if waitReady {
		// Deploy recreates every instance in each targeted pool, so wait for the whole pool.
		waitInstanceIDs := targets.poolInstances(opts.ShardIDs)

		var ready, expected int
		waitForShardsReadyRow(sess, func(onProgress func(ready, expected int)) {
			ready, expected = rt.WaitForShardsReady(ctx, waitInstanceIDs, onProgress)
		})

		if ready < expected {
			// Returned, not just shown: the row is already Failed, but the summary and the
			// exit code are what a script or an agent reads, and plain progress has no rows.
			return &shardsNotReadyError{ready: ready, expected: expected}
		}
	}

	return nil
}

// waitForShardsReadyRow drives the "ready" progress row through WaitForShardsReady
// to a terminal state. waitForReady performs the actual wait and invokes
// onProgress for every poll tick (local.Runtime.WaitForShardsReady). The row is
// set Active on every tick, then closed to Done when ready >= expected or Failed
// ("timed out …") otherwise. The progressed guard is defensive: WaitForShardsReady
// always ticks at least once because its counter starts below zero, so it only
// protects a future waitForReady that could return without reporting anything.
//
// Must run before the enclosing section finishes: phasebox drops upserts to a
// finished section (see Model.upsert), so a terminal update after dash.Run
// returns would be silently lost and the row would keep rendering its spinner.
func waitForShardsReadyRow(sess phasebox.Session, waitForReady func(onProgress func(ready, expected int))) {
	var lastReady, expected int

	progressed := false

	waitForReady(func(ready, exp int) {
		lastReady, expected = ready, exp
		progressed = true

		sess.UpsertRow("ready", "Waiting for shards ready", fmt.Sprintf("%d/%d", ready, exp), phasebox.Active)
	})

	if !progressed {
		return
	}

	state, detail := phasebox.Done, fmt.Sprintf("%d/%d", lastReady, expected)
	if lastReady < expected {
		state, detail = phasebox.Failed, fmt.Sprintf("timed out (%d/%d ready)", lastReady, expected)
	}

	sess.UpsertRow("ready", "Waiting for shards ready", detail, state)
}

// shardsNotReadyError reports instances that were deployed but never answered. It is its
// own type so `world start` can stay attached on it: the shards are up for the picker to
// read, which a stop would take away.
type shardsNotReadyError struct{ ready, expected int }

func (e *shardsNotReadyError) Error() string {
	return fmt.Sprintf("%d/%d instances are serving; check `world logs`", e.ready, e.expected)
}

type reloadTargets struct {
	shardIDs            []string
	instanceIDs         []string
	poolInstances       func(poolIDs []string) []string
	shardIDByInstanceID map[string]string
}

// resolveReloadTargets maps selected instances to their shards.
func resolveReloadTargets(cfg *service.Config, instanceIDs []string) (reloadTargets, error) {
	instances, err := cfg.WorldToml.ResolveInstanceIDs(instanceIDs)
	if err != nil {
		return reloadTargets{}, err
	}

	targets := reloadTargets{
		instanceIDs:         make([]string, 0, len(instances)),
		shardIDByInstanceID: make(map[string]string, len(instances)),
	}

	seenShard := make(map[string]bool, len(instances))
	for _, instance := range instances {
		if !seenShard[instance.ID] {
			seenShard[instance.ID] = true
			targets.shardIDs = append(targets.shardIDs, instance.ID)
		}

		targets.instanceIDs = append(targets.instanceIDs, instance.InstanceID)
		targets.shardIDByInstanceID[instance.InstanceID] = instance.ID
	}

	targets.poolInstances = cfg.WorldToml.PoolInstances

	return targets, nil
}
