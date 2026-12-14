package local

import (
	"context"
	"errors"
	"net/url"
	"strconv"

	"github.com/rotisserie/eris"

	"github.com/argus-labs/world-engine/cli/internal/docker"
	"github.com/argus-labs/world-engine/cli/internal/docker/service"
	"github.com/argus-labs/world-engine/cli/internal/edge"
	"github.com/argus-labs/world-engine/cli/internal/shardclient"
	"github.com/argus-labs/world-engine/cli/internal/worldtoml"
)

// EdgeAddr is where the edge listens; APIEndpoint is its URL for humans and clients.
const (
	EdgeAddr    = edge.DefaultAddr
	APIEndpoint = "http://localhost:8080"
)

// edgeRun identifies one StartEdge invocation so a goroutine that outlives its
// stop cannot clear ownership held by a newer StartEdge call, and StopEdge can
// wait until the listener is closed before returning.
type edgeRun struct {
	cancel context.CancelFunc
	errCh  chan error
	done   chan struct{}
}

// ShardAPIURL is the edge URL of one shard instance, the same path the chart routes on a cluster.
func ShardAPIURL(project, instance string) string {
	return APIEndpoint + "/" + edge.RouteKey(project, instance)
}

// ManagementReader reads where a shard container's management listener is and its token, as
// docker.Client.ShardManagement does.
type ManagementReader interface {
	ShardManagement(ctx context.Context, containerName string) (url string, token string, err error)
}

// ShardManagement returns how to reach the management listener of a shard instance `world start`
// runs, with its token, read from the instance's container: a shard on the new runtime serves its
// debug service and its links' operations there, not at ShardAPIURL. The token is a credential:
// never print it.
func ShardManagement(
	ctx context.Context,
	dc ManagementReader,
	project, instance string,
) (shardclient.Management, error) {
	url, token, err := dc.ShardManagement(ctx, service.WorldShardContainerName(project, instance))
	if err != nil {
		return shardclient.Management{}, eris.Wrapf(err, "the management listener of instance %q", instance)
	}

	return shardclient.Management{URL: url, Token: token}, nil
}

// ShardManagement is ShardManagement for an instance of the runtime's project.
func (r *Runtime) ShardManagement(ctx context.Context, instance string) (shardclient.Management, error) {
	return ShardManagement(ctx, r.docker, r.project(), instance)
}

// SetEdgeAddr overrides the address StartEdge binds, for tests that need a free port
// instead of the real EdgeAddr (which a developer's running world may already hold).
func (r *Runtime) SetEdgeAddr(addr string) { r.edgeAddr = addr }

// RefreshRoutes rebuilds the edge table: every instance in world.toml maps to
// its fixed host port, whether or not its container is up (a down shard answers
// 502, not 404), so reloads from another process keep routing. Without world.toml
// the running shard containers' port bindings are used instead.
func (r *Runtime) RefreshRoutes(ctx context.Context) error {
	org := r.cfg.WorldToml.Organization
	routes := map[string]*url.URL{}

	add := func(org, instance string, u *url.URL) {
		routes[edge.RouteKey(r.project(), instance)] = u
		// The chart routes the org-prefixed path too while organization is set; mirror it.
		if org != "" {
			routes[edge.LegacyRouteKey(org, r.project(), instance)] = u
		}
	}
	for i, sh := range r.cfg.WorldToml.Shards {
		add(org, sh.InstanceID, hostURL(service.ShardHostPort(i)))
	}

	if len(routes) == 0 {
		cs, err := r.docker.ListProjectContainers(ctx, r.project())
		if err != nil {
			return err
		}

		for _, c := range cs {
			if c.Labels[service.RoleLabel] != service.RoleShard || c.State != docker.ContainerRunning {
				continue
			}

			port, err := r.docker.WorldHostPort(ctx, c.Name)
			if err != nil {
				continue
			}

			add(c.Labels[service.OrgLabel], c.Labels[service.InstanceLabel], hostURL(port))
		}
	}

	r.edge.SetRoutes(routes)

	return nil
}

func hostURL(port int) *url.URL {
	return &url.URL{Scheme: "http", Host: "127.0.0.1:" + strconv.Itoa(port)}
}

// Routes returns the current edge table, for status output and tests.
func (r *Runtime) Routes() map[string]*url.URL { return r.edge.Routes() }

func (r *Runtime) servesEdge() bool {
	r.edgeMu.Lock()
	defer r.edgeMu.Unlock()

	return r.edgeRun != nil
}

// StartEdge binds EdgeAddr synchronously and serves the proxy in the background
// until ctx ends or StopEdge is called. Calling StartEdge while an edge is
// already running returns the existing error channel without re-binding.
func (r *Runtime) StartEdge(ctx context.Context) (<-chan error, error) {
	r.edgeMu.Lock()
	defer r.edgeMu.Unlock()

	if r.edgeRun != nil {
		return r.edgeRun.errCh, nil
	}

	edgeCtx, cancel := context.WithCancel(ctx)

	ln, err := r.edge.Listen(edgeCtx, r.edgeAddr)
	if err != nil {
		cancel()
		return nil, err
	}

	run := &edgeRun{
		cancel: cancel,
		errCh:  make(chan error, 1),
		done:   make(chan struct{}),
	}
	r.edgeRun = run

	go func() {
		defer close(run.done)

		err := r.edge.ServeListener(edgeCtx, ln)

		r.edgeMu.Lock()
		if r.edgeRun == run {
			r.edgeRun = nil
		}
		r.edgeMu.Unlock()

		run.errCh <- err
	}()

	return run.errCh, nil
}

// StopEdge stops this runtime's edge proxy (if running), waits for its listener
// to close so an immediate StartEdge can re-bind EdgeAddr, and releases edge
// ownership so CheckLayout guards reloads again. Idempotent.
func (r *Runtime) StopEdge() {
	r.edgeMu.Lock()
	run := r.edgeRun
	r.edgeRun = nil
	r.edgeMu.Unlock()

	if run != nil {
		run.cancel()
		<-run.done
	}
}

type shardPortInspector interface {
	WorldHostPort(ctx context.Context, containerName string) (int, error)
}

// CheckLayout refuses a reload whose world.toml no longer matches the running world. An
// instance's host port is its position in world.toml, and the edge in `world start`
// built its routes from that once; a reload from another process that moves an instance
// to a new port, or adds one, would leave that proxy sending a route to the wrong
// container (or nowhere) with no error. The process serving the edge refreshes its own
// routes and skips this.
func (r *Runtime) CheckLayout(ctx context.Context) error {
	if r.servesEdge() {
		return nil
	}

	return checkLayout(ctx, r.docker, r.docker, r.project(), r.cfg.WorldToml.Shards)
}

func checkLayout(
	ctx context.Context,
	lister containerLister,
	inspector shardPortInspector,
	project string,
	shards []worldtoml.Shard,
) error {
	cs, err := lister.ListProjectContainers(ctx, project)
	if err != nil {
		return err
	}

	ports, err := collectShardPorts(ctx, cs, inspector)
	if err != nil {
		return err
	}

	return layoutMismatch(shards, ports)
}

// collectShardPorts returns cancellation instead of a partial map, which could
// produce a false layout mismatch. Other inspect errors are skipped.
func collectShardPorts(
	ctx context.Context,
	cs []docker.ContainerSummary,
	inspector shardPortInspector,
) (map[string]int, error) {
	ports := make(map[string]int)

	for _, c := range cs {
		if c.Labels[service.RoleLabel] != service.RoleShard {
			continue
		}

		port, err := inspector.WorldHostPort(ctx, c.Name)
		if err != nil {
			if errors.Is(err, context.Canceled) {
				return nil, err
			}

			continue
		}

		ports[c.Labels[service.InstanceLabel]] = port
	}

	return ports, nil
}

// layoutMismatch compares world.toml's instances with the ports the existing shard
// containers hold; ports is empty when no shard has been deployed yet.
func layoutMismatch(shards []worldtoml.Shard, ports map[string]int) error {
	if len(ports) == 0 {
		return nil
	}

	for i, sh := range shards {
		want := service.ShardHostPort(i)

		got, ok := ports[sh.InstanceID]
		switch {
		case !ok:
			return eris.Errorf(
				"instance %q was added to world.toml after `world start`; "+
					"stop and start the world again so it is routed", sh.InstanceID)
		case got != want:
			return eris.Errorf(
				"instance %q would move from port %d to %d: the shard list in world.toml changed since `world start`; "+
					"stop and start the world again", sh.InstanceID, got, want)
		}
	}

	return nil
}
