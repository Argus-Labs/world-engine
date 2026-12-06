// Package local runs a world as Docker containers: one network, NATS and Postgres
// per project, one container per shard instance, plus the in-process edge proxy
// that gives them the same /<project>/<instance> URLs a cluster serves.
package local

import (
	"context"
	"errors"
	"fmt"
	"sync"

	"github.com/rotisserie/eris"

	"github.com/argus-labs/world-engine/cli/pkg/docker"
	"github.com/argus-labs/world-engine/cli/pkg/docker/service"
	"github.com/argus-labs/world-engine/cli/pkg/edge"
	"github.com/argus-labs/world-engine/cli/pkg/natsstate"
	worldtoml "github.com/argus-labs/world-engine/cli/pkg/toml"
)

// NatsHostURL is how the host (world reload --purge, clients) reaches the project's NATS.
const NatsHostURL = "nats://127.0.0.1:4222"

// DBEndpoint is the project Postgres as seen from the host.
const DBEndpoint = "localhost:5432"

// Runtime drives one project's containers and routes.
type Runtime struct {
	docker *docker.Client
	cfg    *service.Config
	edge   *edge.Edge

	// edgeMu protects edgeRun, which is non-nil while this process owns the edge
	// proxy and refreshes its own routes (see CheckLayout).
	edgeMu  sync.Mutex
	edgeRun *edgeRun
	// edgeAddr is the address StartEdge binds. Defaults to EdgeAddr; tests override it
	// via SetEdgeAddr to bind a free port instead of contending for the real edge port.
	edgeAddr string
	// probeHostPort maps a shard instance index to the host port that readiness
	// probes dial. Defaults to service.ShardHostPort; in-package tests assign it
	// directly to point probes at free ports instead of the production 8081+i a
	// developer's running world may hold. Only WaitForShardsReady reads it — deploy,
	// routes, and layout checks still use service.ShardHostPort.
	probeHostPort func(int) int
}

// New wraps a Docker client opened on the project (docker.WithClient).
func New(dc *docker.Client, cfg *service.Config) *Runtime {
	return &Runtime{
		docker:        dc,
		cfg:           cfg,
		edge:          edge.New(),
		edgeAddr:      EdgeAddr,
		probeHostPort: service.ShardHostPort,
	}
}

// Config returns the project config the runtime was opened on.
func (r *Runtime) Config() *service.Config { return r.cfg }

// SetConfig replaces the runtime's (and underlying Docker client's) project config
// in place, keeping the running edge proxy alive across world.toml edits.
func (r *Runtime) SetConfig(cfg *service.Config) {
	r.cfg = cfg
	if r.docker != nil {
		r.docker.SetConfig(cfg)
	}
}

func (r *Runtime) project() string { return r.cfg.WorldToml.Project }

// StartPlatform prunes orphaned shard containers, creates the network, and starts
// NATS, the project DB, and image-kind [[services]], waiting for each to be ready.
// step reports progress labels and may be nil.
func (r *Runtime) StartPlatform(ctx context.Context, step func(string)) error {
	if step == nil {
		step = func(string) {}
	}

	// Prune removed shards before NATS comes up, so an orphan cannot reconnect
	// and snapshot or hold a port the new instance set needs.
	if err := r.PruneOrphanedShards(ctx); err != nil {
		return eris.Wrap(err, "prune orphaned shards")
	}

	step("Network")

	if err := r.docker.EnsureNetwork(ctx, service.NetworkName(r.project())); err != nil {
		return err
	}

	svcs := service.PlatformServices(r.cfg)
	// Recreate so a changed world.toml (image, env, ports) takes effect; volumes stay.
	return r.docker.RecreateContainers(ctx, svcs, func(p docker.Progress) {
		if p.State == docker.StateStarting && p.Err == nil {
			step(p.Name)
		}
	})
}

// DeployOpts selects pools to deploy; OnResult reports each pool as it finishes.
type DeployOpts struct {
	ShardIDs []string
	OnResult func(shardID string, err error)
}

// Deploy recreates every instance container of the given pools on the current
// image and env, starts them, and refreshes the edge routes. Instances that
// stopped keep their volumes; the containers themselves are replaced.
func (r *Runtime) Deploy(ctx context.Context, opts DeployOpts) error {
	report := func(id string, err error) {
		if opts.OnResult != nil {
			opts.OnResult(id, err)
		}
	}

	if len(opts.ShardIDs) == 0 {
		return eris.New("Deploy: at least one shard is required")
	}

	var firstErr error

	for _, shardID := range opts.ShardIDs {
		svcs := r.shardServices(shardID)

		var err error
		if len(svcs) == 0 {
			err = eris.Errorf("shard %q not found in world.toml", shardID)
		} else {
			err = r.recreate(ctx, svcs)
		}

		if err != nil && firstErr == nil {
			firstErr = err
		}

		report(shardID, err)
	}

	if err := r.RefreshRoutes(ctx); err != nil && firstErr == nil {
		firstErr = err
	}

	return firstErr
}

// DeployServices recreates the path-kind [[services]] (built from source) on their new images.
func (r *Runtime) DeployServices(ctx context.Context) error {
	svcs := service.SourceGameServices(r.cfg)
	if len(svcs) == 0 {
		return nil
	}

	return r.recreate(ctx, svcs)
}

func (r *Runtime) recreate(ctx context.Context, svcs []service.Service) error {
	return r.docker.RecreateContainers(ctx, svcs, nil)
}

// shardServices returns the instance containers of one pool, in world.toml order.
func (r *Runtime) shardServices(shardID string) []service.Service {
	var out []service.Service

	for i, sh := range r.cfg.WorldToml.Shards {
		if sh.ID == shardID {
			out = append(out, service.CardinalFromShard(r.cfg, sh, service.ShardHostPort(i)))
		}
	}

	return out
}

// UndeployShard removes one pool's containers, keeping volumes, and drops its routes.
func (r *Runtime) UndeployShard(ctx context.Context, shardID string) error {
	names, err := r.containerNames(ctx, func(c docker.ContainerSummary) bool {
		return c.Labels[service.RoleLabel] == service.RoleShard && c.Labels[service.ShardIDLabel] == shardID
	})
	if err != nil {
		return err
	}

	if err := r.docker.RemoveContainers(ctx, names, true, nil); err != nil {
		return err
	}

	return r.RefreshRoutes(ctx)
}

// PruneOrphanedShards removes shard containers whose instance no longer exists in
// world.toml; volumes stay.
func (r *Runtime) PruneOrphanedShards(ctx context.Context) error {
	names, err := r.containerNames(ctx, orphanedShard(r.cfg.WorldToml.Shards))
	if err != nil {
		return err
	}

	if len(names) == 0 {
		return nil
	}

	return r.docker.RemoveContainers(ctx, names, true, nil)
}

// orphanedShard matches shard containers whose instance label is not in shards.
func orphanedShard(shards []worldtoml.Shard) func(docker.ContainerSummary) bool {
	known := map[string]bool{}
	for _, sh := range shards {
		known[sh.InstanceID] = true
	}

	return func(c docker.ContainerSummary) bool {
		return c.Labels[service.RoleLabel] == service.RoleShard && !known[c.Labels[service.InstanceLabel]]
	}
}

// PurgeShardState wipes one instance's state, wherever its runtime keeps it: the journal volume
// of a shard on the Cardinal host, and the JetStream snapshot bucket of a shard of the first
// Cardinal (world-engine up to v0.18). An instance has one of the two and the other is missing
// or empty, which is fine. The instance must be undeployed: a volume in use is not removed.
func (r *Runtime) PurgeShardState(ctx context.Context, instanceID string) error {
	return errors.Join(
		natsstate.PurgeShard(ctx, NatsHostURL, r.project(), instanceID),
		r.docker.RemoveVolumes(ctx, []string{service.ShardJournalVolumeName(r.project(), instanceID)}),
	)
}

// PurgeShard undeploys a shard's containers (so no replica can re-snapshot over
// the wipe) and purges the state of each named instance. onStep receives
// progress labels and may be nil. Real wipe failures take precedence over a
// sibling [context.Canceled] so Ctrl+C on a later instance never masks an earlier
// real failure in callers that treat cancellation as silent.
func (r *Runtime) PurgeShard(
	ctx context.Context,
	shardID string,
	instanceIDs []string,
	onStep func(step string),
) error {
	return purgeShard(ctx, r.UndeployShard, r.PurgeShardState, shardID, instanceIDs, onStep)
}

func purgeShard(
	ctx context.Context,
	undeploy func(context.Context, string) error,
	wipe func(context.Context, string) error,
	shardID string,
	instanceIDs []string,
	onStep func(step string),
) error {
	if onStep != nil {
		onStep("undeploying")
	}

	if err := undeploy(ctx, shardID); err != nil {
		return eris.Wrapf(err, "undeploy shard %s for purge", shardID)
	}

	var (
		realErrs  []error
		cancelErr error
	)

	for _, instanceID := range instanceIDs {
		if onStep != nil {
			onStep(fmt.Sprintf("wiping state for %s", instanceID))
		}

		if err := wipe(ctx, instanceID); err != nil {
			wrapped := eris.Wrapf(err, "wipe state for shard %s", instanceID)
			if errors.Is(err, context.Canceled) {
				if cancelErr == nil {
					cancelErr = wrapped
				}
			} else {
				realErrs = append(realErrs, wrapped)
			}
		}
	}

	if len(realErrs) > 0 {
		return errors.Join(realErrs...)
	}

	return cancelErr
}

// Stop stops every container of the project; volumes and containers stay for the next start.
func (r *Runtime) Stop(ctx context.Context, progress func(docker.Progress)) error {
	names, err := r.containerNames(ctx, nil)
	if err != nil {
		return err
	}

	return r.docker.StopContainers(ctx, names, progress)
}

// Purge removes the project's containers, volumes and network; images too when asked.
func (r *Runtime) Purge(ctx context.Context, images bool, progress func(docker.Progress)) error {
	names, err := r.containerNames(ctx, nil)
	if err != nil {
		return err
	}

	if err := r.docker.RemoveContainers(ctx, names, false, progress); err != nil {
		return err
	}
	// Sweep by name too: RemoveContainers only reaches volumes of containers that still exist.
	if err := r.docker.RemoveVolumes(ctx, service.VolumeNames(r.cfg)); err != nil {
		return err
	}

	if err := r.docker.RemoveNetwork(ctx, service.NetworkName(r.project())); err != nil {
		return err
	}

	if images {
		return r.docker.PruneCardinalImages(ctx)
	}

	return nil
}

// containerLister is the subset of the Docker client that lists a project's
// containers. *docker.Client satisfies it; tests substitute a fake to exercise
// IsRunning without a running daemon (mirroring the dockerImageClient seam in
// pkg/docker).
type containerLister interface {
	ListProjectContainers(ctx context.Context, project string) ([]docker.ContainerSummary, error)
}

// IsRunning reports whether the project's NATS is running: the platform is what
// a world start left behind, so reload and logs still work after every shard crashed.
func (r *Runtime) IsRunning(ctx context.Context) (bool, error) {
	return isPlatformRunning(ctx, r.docker, r.project())
}

// EnsureRunning returns nil when the project's platform is running, an actionable
// refusal when it is stopped, or the wrapped Docker error.
func (r *Runtime) EnsureRunning(ctx context.Context) error {
	running, err := r.IsRunning(ctx)
	return checkRunning(running, err)
}

func checkRunning(running bool, err error) error {
	if err != nil {
		return eris.Wrap(err, "check world status")
	}

	if !running {
		return eris.New("world is not running — start it with `world start`")
	}

	return nil
}

// isPlatformRunning reports whether the project's NATS container is running.
// Extracted from IsRunning so the detection can be unit-tested against a fake
// container list instead of a live daemon.
func isPlatformRunning(ctx context.Context, lister containerLister, project string) (bool, error) {
	cs, err := lister.ListProjectContainers(ctx, project)
	if err != nil {
		return false, err
	}

	return natsRunning(cs), nil
}

// natsRunning reports whether any of the project's containers is a running NATS.
// A stopped world's NATS is present but not "running", so this is what tells a
// reload target from a stopped one — the platform is what a `world start` left
// behind, not the shards (which may have crashed while NATS stayed up).
func natsRunning(containers []docker.ContainerSummary) bool {
	for _, c := range containers {
		if c.Labels[service.RoleLabel] == service.RoleNATS && c.State == docker.ContainerRunning {
			return true
		}
	}

	return false
}

func (r *Runtime) containerNames(ctx context.Context, keep func(docker.ContainerSummary) bool) ([]string, error) {
	cs, err := r.docker.ListProjectContainers(ctx, r.project())
	if err != nil {
		return nil, err
	}

	names := make([]string, 0, len(cs))
	for _, c := range cs {
		if keep == nil || keep(c) {
			names = append(names, c.Name)
		}
	}

	return names, nil
}

// PlatformContainers lists the non-shard containers of the project (nats, db, services), for log pickers.
func (r *Runtime) PlatformContainers() []string {
	out := []string{service.NatsContainerName(r.project())}
	if service.NeedsAutoProjectDB(r.cfg.WorldToml) {
		out = append(out, service.ProjectDBContainerName(r.project()))
	}

	for _, gs := range r.cfg.WorldToml.Services {
		out = append(out, service.GameServiceContainerName(r.project(), gs.ID))
	}

	return out
}
