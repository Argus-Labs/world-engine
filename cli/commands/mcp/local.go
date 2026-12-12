package mcp

import (
	"context"
	"log/slog"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/rotisserie/eris"

	"github.com/argus-labs/world-engine/cli/internal/shardv2"
	"github.com/argus-labs/world-engine/cli/pkg/docker"
	"github.com/argus-labs/world-engine/cli/pkg/docker/service"
	"github.com/argus-labs/world-engine/cli/pkg/local"
	worldtoml "github.com/argus-labs/world-engine/cli/pkg/toml"
	"github.com/argus-labs/world-engine/cli/pkg/worldstatus"
)

// logWindow bounds how long a log fetch follows a live container: the tail is
// replayed immediately, then the context expires and the stream returns.
const logWindow = 3 * time.Second

// resolveProject returns the explicit project, else the one in the working directory's world.toml.
func resolveProject(project string) (string, error) {
	if p := strings.TrimSpace(project); p != "" {
		return p, nil
	}

	cwd, err := os.Getwd()
	if err != nil {
		return "", eris.Wrap(err, "current directory")
	}

	cfg, err := worldtoml.LoadDir(cwd)
	if err != nil {
		return "", eris.Wrap(err, "project not given and no world.toml in the working directory")
	}

	return cfg.Project, nil
}

// worlds holds one Runtime per project this MCP server has started or reloaded.
// Each Runtime owns its in-process edge proxy, so routes refreshed by a reload
// reach the proxy clients are talking to.
type worlds struct {
	mu       sync.Mutex
	runtimes map[string]*local.Runtime
	locks    map[string]*sync.Mutex

	// shards holds the clients of the shards on the new runtime that tool calls reached.
	shards v2Clients
	// management finds the management listener of an instance of a running world. Nil reads it
	// from the instance's container.
	management func(ctx context.Context, project, instance string) (shardv2.Management, error)
}

func newWorlds() *worlds {
	return &worlds{
		runtimes: map[string]*local.Runtime{},
		locks:    map[string]*sync.Mutex{},
	}
}

// lock serializes tool calls on one project and returns the release. mcp-go runs tool
// calls in parallel; open updates a runtime's config in place and the lifecycle tools
// recreate its containers, so readers hold the lock too and never see a half-written
// config or two reloads racing over the same containers. Not held across tool calls.
func (w *worlds) lock(project string) func() {
	w.mu.Lock()

	m, ok := w.locks[project]
	if !ok {
		m = &sync.Mutex{}
		w.locks[project] = m
	}
	w.mu.Unlock()
	m.Lock()

	return m.Unlock
}

// open returns the Runtime for the world at worldPath, creating and caching it, with the
// project locked until release is called.
//
// world.toml is re-read on every call and the cached runtime adopts it via SetConfig.
// `world mcp` is a long-lived server, so keeping the first snapshot would pin it for
// the whole session. The runtime is updated in place rather than replaced because it
// owns the running edge proxy.
func (w *worlds) open(worldPath string) (*local.Runtime, func(), error) {
	cfg, err := docker.NewClientConfig(worldPath, false)
	if err != nil {
		return nil, nil, err
	}

	project := cfg.WorldToml.Project
	release := w.lock(project)
	w.mu.Lock()
	defer w.mu.Unlock()

	if rt, ok := w.runtimes[project]; ok {
		rt.SetConfig(cfg)
		return rt, release, nil
	}

	dc, err := docker.NewClient(cfg, &docker.ClientOptions{Logger: slog.Default()})
	if err != nil {
		release()
		return nil, nil, eris.Wrap(err, "docker client")
	}

	rt := local.New(dc, cfg)
	w.runtimes[project] = rt

	return rt, release, nil
}

// forPreflight returns a Runtime configured with cfg for pre-build validation,
// with the project locked until release is called. Unlike open, it does not cache
// a new Runtime or leave a cached Runtime mutated after release, so a failed
// preflight cannot pollute w.runtimes.
func (w *worlds) forPreflight(cfg *service.Config) (*local.Runtime, func(), error) {
	project := cfg.WorldToml.Project
	release := w.lock(project)
	w.mu.Lock()
	rt, ok := w.runtimes[project]
	w.mu.Unlock()

	if ok {
		prevCfg := rt.Config()
		rt.SetConfig(cfg)

		return rt, func() {
			rt.SetConfig(prevCfg)
			release()
		}, nil
	}

	dc, err := docker.NewClient(cfg, &docker.ClientOptions{Logger: slog.Default()})
	if err != nil {
		release()
		return nil, nil, eris.Wrap(err, "docker client")
	}

	return local.New(dc, cfg), func() { _ = dc.Close(); release() }, nil
}

// reader returns a Runtime for reads on a project, with the project locked until done is
// called: the cached one when this server started it (refreshed from world.toml if on disk),
// else one built from the project label alone (no world.toml needed; status and logs come
// from the containers).
func (w *worlds) reader(project string) (*local.Runtime, func(), error) {
	project, err := resolveProject(project)
	if err != nil {
		return nil, nil, err
	}

	release := w.lock(project)
	w.mu.Lock()
	rt, ok := w.runtimes[project]
	w.mu.Unlock()

	if ok {
		refreshCachedRuntimeConfig(rt)
		return rt, release, nil
	}

	cfg := &service.Config{
		NATSURL:         service.NatsURL(project),
		WorldToml:       worldtoml.Config{Project: project},
		ManagementToken: service.NewManagementToken(),
	}

	dc, err := docker.NewClient(cfg, &docker.ClientOptions{Logger: slog.Default()})
	if err != nil {
		release()
		return nil, nil, eris.Wrap(err, "docker client")
	}

	return local.New(dc, cfg), func() { _ = dc.Close(); release() }, nil
}

// refreshCachedRuntimeConfig reloads world.toml from disk for a cached Runtime so
// read tools reflect edits made outside MCP (such as pool_size changes or removed
// shards). When world.toml is gone or renamed to another project, it clears stale
// shard declarations while keeping RootDir so a restored world.toml is picked up.
func refreshCachedRuntimeConfig(rt *local.Runtime) {
	cur := rt.Config()
	if cur == nil || cur.RootDir == "" {
		return
	}

	fresh, err := docker.NewClientConfig(cur.RootDir, false)
	if err == nil && fresh.WorldToml.Project == cur.WorldToml.Project {
		rt.SetConfig(fresh)
		return
	}

	project := cur.WorldToml.Project
	rt.SetConfig(&service.Config{
		RootDir:         cur.RootDir,
		NATSURL:         service.NatsURL(project),
		WorldToml:       worldtoml.Config{Project: project},
		ManagementToken: service.NewManagementToken(),
	})
}

// worldStatus reads the project's full pool status (including inspects and HTTP readiness probes).
func (w *worlds) worldStatus(ctx context.Context, project string) ([]worldstatus.PoolStatus, error) {
	rt, done, err := w.reader(project)
	if err != nil {
		return nil, err
	}
	defer done()

	status, err := rt.Status(ctx)
	if err != nil {
		return nil, eris.Wrap(err, "world status request failed")
	}

	return status, nil
}

// listShardInstances lists shard containers for project in a single Docker list call
// (no per-container inspect, no HTTP readiness probes).
func (w *worlds) listShardInstances(ctx context.Context, project string) ([]local.ShardInstanceInfo, error) {
	rt, done, err := w.reader(project)
	if err != nil {
		return nil, err
	}
	defer done()

	instances, err := rt.ListShardInstances(ctx)
	if err != nil {
		return nil, eris.Wrap(err, "failed to list shard containers")
	}

	return instances, nil
}

// toShardPools converts the runtime status into the MCP status shape.
func toShardPools(status []worldstatus.PoolStatus) []ShardPool {
	pools := make([]ShardPool, 0, len(status))
	for _, p := range status {
		instances := make([]ShardInstance, 0, len(p.Instances))
		for _, inst := range p.Instances {
			instances = append(instances, ShardInstance{
				Name:         inst.Name,
				Container:    inst.Runtime,
				Phase:        inst.Phase,
				Ready:        inst.Ready,
				RestartCount: inst.RestartCount,
				Age:          inst.Age,
			})
		}

		pools = append(pools, ShardPool{
			ShardID:   p.ShardID,
			PoolSize:  p.PoolSize,
			Image:     p.Image,
			Phase:     p.Phase,
			Instances: instances,
		})
	}

	return pools
}

// shardContainers returns the container names backing a shard. With instanceName
// empty, every instance of the pool; otherwise only the matching instance, using
// lenient matching (see instanceMatches) so "game 5"/"game5"/"game-5"/"5" all
// resolve to instance "game-5".
func shardContainers(instances []local.ShardInstanceInfo, shardID, instanceName string) []string {
	var names []string

	for _, inst := range instances {
		if inst.ShardID != shardID {
			continue
		}

		if instanceName != "" && !instanceMatches(inst.InstanceName, shardID, instanceName) {
			continue
		}

		if inst.Container != "" {
			names = append(names, inst.Container)
		}
	}

	return names
}

// normalizeInstanceKey reduces an instance identifier to a comparison key,
// dropping case and any separators/spaces so "game 5", "game5" and "GAME-5"
// reduce to the same key as "game-5".
func normalizeInstanceKey(s string) string {
	var b strings.Builder

	for _, r := range strings.ToLower(s) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
		}
	}

	return b.String()
}

// instanceMatches reports whether the instance named instName satisfies
// a user-supplied reference for the given shard, tolerating separator/spacing/
// case variants. A pool's first instance is the bare shard ID (there is no
// "<shard>-1"), so it also matches an index-1 reference ("game 1"/"1"); a
// "<shard>-N" instance additionally matches the bare index "N".
func instanceMatches(instName, shardID, input string) bool {
	if input == "" {
		return false
	}

	if instName == input {
		return true
	}

	in := normalizeInstanceKey(input)
	normInst := normalizeInstanceKey(instName)
	normShard := normalizeInstanceKey(shardID)

	if in == normInst {
		return true
	}

	if instName == shardID {
		return in == "1" || in == normShard+"1"
	}

	if idx, ok := strings.CutPrefix(normInst, normShard); ok && idx != "" {
		return in == idx
	}

	return false
}

// shardInstanceNames lists a shard's instance names, for "instance not found" errors.
func shardInstanceNames(instances []local.ShardInstanceInfo, shardID string) []string {
	var names []string

	for _, inst := range instances {
		if inst.ShardID == shardID {
			names = append(names, inst.InstanceName)
		}
	}

	return names
}

// errInstanceNotFound is the uniform "instance not found" error, listing the
// shard's live instances so the caller can correct the reference.
func errInstanceNotFound(instances []local.ShardInstanceInfo, shardID, instanceName string) error {
	return eris.Errorf("instance %q not found for shard %q; available instances: %v",
		instanceName, shardID, shardInstanceNames(instances, shardID))
}

// resolveInstanceName canonicalizes a user-supplied instance reference for a
// shard against the live instances (lenient matching, scoped to the shard's own
// pool). Empty input defaults to the pool's first instance (the bare shard ID).
func (w *worlds) resolveInstanceName(ctx context.Context, project, shardID, instanceName string) (string, error) {
	instanceName = strings.TrimSpace(instanceName)
	if instanceName == "" {
		return shardID, nil
	}

	instances, err := w.listShardInstances(ctx, project)
	if err != nil {
		return "", err
	}

	for _, inst := range instances {
		if inst.ShardID == shardID && instanceMatches(inst.InstanceName, shardID, instanceName) {
			return inst.InstanceName, nil
		}
	}

	return "", errInstanceNotFound(instances, shardID, instanceName)
}

// containerLogReader is the slice of *local.Runtime the one-shot log path uses, so it
// can be unit-tested with a fake.
type containerLogReader interface {
	StreamContainerLogs(
		ctx context.Context,
		name string,
		opts worldstatus.LogsOpts,
		out chan<- worldstatus.LogLine,
	) error
}

// collectContainerLogs returns up to tail lines of one container, following it for logWindow.
func (w *worlds) collectContainerLogs(ctx context.Context, project, container string, tail int32) (string, error) {
	rt, done, err := w.reader(project)
	if err != nil {
		return "", err
	}
	defer done()

	return collectContainerLogsFrom(ctx, rt, container, tail)
}

// collectContainerLogsFrom fetches one container's logs. Unlike the TUI stream, a
// missing container is an error (local.ErrContainerNotFound), not empty output: a
// one-shot caller cannot otherwise tell it from a container that logged nothing.
func collectContainerLogsFrom(
	ctx context.Context,
	rt containerLogReader,
	container string,
	tail int32,
) (string, error) {
	out := make(chan worldstatus.LogLine, 256)

	errCh := make(chan error, 1)
	go func() {
		errCh <- rt.StreamContainerLogs(ctx, container, worldstatus.LogsOpts{
			TailLines: tail, FollowWindow: logWindow, MissingIsError: true,
		}, out)
	}()

	var b strings.Builder
	for line := range out {
		b.WriteString(line.Line)
		b.WriteByte('\n')
	}

	err := <-errCh
	switch {
	case eris.Is(err, local.ErrContainerNotFound):
		return "", eris.Wrap(err, container)
	case err != nil:
		return "", eris.Wrapf(err, "logs for %s", container)
	case b.Len() == 0 && ctx.Err() != nil:
		// The stream swallows ctx errors; nothing arrived, so the budget was already spent.
		return "", eris.Wrapf(ctx.Err(), "logs for %s", container)
	}

	return b.String(), nil
}

// deployedShard is one running shard pool's world identity, read from container labels.
type deployedShard struct {
	ShardID      string
	Organization string
	Project      string
}

// deployedShards lists the project's running shard pools with their organization/project
// from container labels; a stopped or exited instance is not somewhere to send an RPC.
func (w *worlds) deployedShards(ctx context.Context, project string) ([]deployedShard, error) {
	instances, err := w.listShardInstances(ctx, project)
	if err != nil {
		return nil, err
	}

	seen := map[string]bool{}

	var out []deployedShard

	for _, inst := range instances {
		if inst.State != docker.ContainerRunning || seen[inst.ShardID] {
			continue
		}

		seen[inst.ShardID] = true
		out = append(out, deployedShard{
			ShardID:      inst.ShardID,
			Organization: inst.Organization,
			Project:      inst.Project,
		})
	}

	return out, nil
}

// resolveShardWorld returns the project of a deployed shard; an explicit project
// short-circuits the lookup. The organization is no longer part of a shard's address.
func (w *worlds) resolveShardWorld(ctx context.Context, shardID, project string) (string, error) {
	if project != "" {
		return project, nil
	}

	shards, err := w.deployedShards(ctx, project)
	if err != nil {
		return "", err
	}

	for _, s := range shards {
		if s.ShardID == shardID {
			return s.Project, nil
		}
	}

	available := make([]string, 0, len(shards))
	for _, s := range shards {
		available = append(available, s.ShardID)
	}

	return "", eris.Errorf("shard %q is not running; running shards: %v", shardID, available)
}
