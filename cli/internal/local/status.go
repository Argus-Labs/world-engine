package local

import (
	"context"
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"sync"
	"time"

	"github.com/argus-labs/world-engine/cli/internal/docker"
	"github.com/argus-labs/world-engine/cli/internal/docker/service"
	"github.com/argus-labs/world-engine/cli/internal/status"
)

const (
	// shardReadyTimeout bounds WaitForShardsReady so a crash-looping shard cannot hang a reload.
	shardReadyTimeout = 2 * time.Minute
	// shardProbeTimeout bounds one readiness request.
	shardProbeTimeout = 2 * time.Second
)

// probeClient has no keep-alives: a pooled connection to a container that has since been
// replaced would answer for its successor.
//
//nolint:gochecknoglobals // a stateless client shared by every readiness probe
var probeClient = &http.Client{
	Transport:     &http.Transport{DisableKeepAlives: true},
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

// ShardInstanceInfo is lightweight shard container metadata from a single docker ps
// call (no per-container inspect, no HTTP readiness probe).
type ShardInstanceInfo struct {
	ShardID      string
	InstanceName string
	Container    string
	State        string
	Organization string
	Project      string
}

// ListShardInstances lists every shard container of the project in a single
// Docker list call, sorted by instance name, without inspecting containers or
// running HTTP readiness probes.
func (r *Runtime) ListShardInstances(ctx context.Context) ([]ShardInstanceInfo, error) {
	cs, err := r.docker.ListProjectContainers(ctx, r.project())
	if err != nil {
		return nil, err
	}

	return shardInstancesFromContainers(cs), nil
}

func shardInstancesFromContainers(cs []docker.ContainerSummary) []ShardInstanceInfo {
	var out []ShardInstanceInfo

	for _, c := range cs {
		if c.Labels[service.RoleLabel] != service.RoleShard {
			continue
		}

		out = append(out, ShardInstanceInfo{
			ShardID:      c.Labels[service.ShardIDLabel],
			InstanceName: c.Labels[service.InstanceLabel],
			Container:    c.Name,
			State:        c.State,
			Organization: c.Labels[service.OrgLabel],
			Project:      c.Labels[service.ProjectLabel],
		})
	}

	sort.Slice(out, func(a, b int) bool { return out[a].InstanceName < out[b].InstanceName })

	return out
}

// Status reports every pool: those in world.toml (so undeployed ones show as
// NotDeployed) and any other shard container carrying the project label, so a
// runtime opened without world.toml still sees
// what is running.
func (r *Runtime) Status(ctx context.Context) ([]status.Pool, error) {
	cs, err := r.docker.ListProjectContainers(ctx, r.project())
	if err != nil {
		return nil, err
	}

	now := time.Now()

	var out []status.Pool

	index := map[string]int{}
	pool := func(shardID string) *status.Pool {
		if p, ok := index[shardID]; ok {
			return &out[p]
		}

		index[shardID] = len(out)
		out = append(
			out,
			status.Pool{ShardID: shardID, Image: service.WorldShardImageName(r.project(), shardID)},
		)

		return &out[len(out)-1]
	}

	declared := map[string]int32{}
	for _, sh := range r.cfg.WorldToml.Shards {
		declared[sh.ID]++
		pool(sh.ID)
	}

	ports := make(map[string]int)

	for _, c := range cs {
		if c.Labels[service.RoleLabel] != service.RoleShard {
			continue
		}

		p := pool(c.Labels[service.ShardIDLabel])

		inst := status.Instance{Name: c.Labels[service.InstanceLabel], Runtime: c.Name, Phase: c.State}
		if st, err := r.docker.ContainerState(ctx, c.Name); err == nil {
			inst.RestartCount = int32(st.RestartCount)
			if st.Running && !st.StartedAt.IsZero() {
				inst.Age = humanDuration(now.Sub(st.StartedAt))
			}

			if st.Running && st.WorldHostPort > 0 {
				ports[inst.Runtime] = st.WorldHostPort
			}
		}

		p.Instances = append(p.Instances, inst)
	}

	ready := probeInstances(ctx, ports)

	for i := range out {
		for j := range out[i].Instances {
			inst := &out[i].Instances[j]
			inst.Ready = ready[inst.Runtime]
		}

		sort.Slice(out[i].Instances, func(a, b int) bool { return out[i].Instances[a].Name < out[i].Instances[b].Name })
		out[i].PoolSize = max(declared[out[i].ShardID], int32(len(out[i].Instances)))
		out[i].Phase = poolPhase(out[i])
	}

	return out, nil
}

func poolPhase(p status.Pool) string {
	if len(p.Instances) == 0 {
		return "NotDeployed"
	}

	running := 0

	for _, in := range p.Instances {
		if in.Phase == docker.ContainerRunning {
			running++
		}
	}

	switch {
	case running == 0:
		return "Stopped"
	case running == int(p.PoolSize):
		return "Running"
	default:
		return "Partial"
	}
}

func humanDuration(d time.Duration) string {
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%ds", int(d.Seconds()))
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	default:
		return fmt.Sprintf("%dh", int(d.Hours()))
	}
}

// shardReady reports whether the shard on a host port is serving. Dialling the port is
// not enough: Docker's proxy accepts connections the moment the container starts, so a
// shard that is still booting — or has already crashed — would look ready. Only a reply
// to an HTTP request comes from the process itself.
func shardReady(ctx context.Context, port int) bool {
	ctx, cancel := context.WithTimeout(ctx, shardProbeTimeout)
	defer cancel()

	url := "http://127.0.0.1:" + strconv.Itoa(port) + "/readyz"

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return false
	}

	resp, err := probeClient.Do(req)
	if err != nil {
		return false
	}

	_ = resp.Body.Close()

	// Older shards have no probe endpoint and answer 404 on every unknown
	// path. A redirect or an explicit refusal never signals readiness.
	return resp.StatusCode == http.StatusNotFound || resp.StatusCode/100 == 2
}

// Probe independent instances concurrently. One stalled shard should not
// spend the entire wait budget ahead of healthy siblings in a large pool.
func probeInstances(ctx context.Context, ports map[string]int) map[string]bool {
	const parallelism = 16

	var wg sync.WaitGroup

	jobs := make(chan string, len(ports))

	results := make(chan string, len(ports))
	for name := range ports {
		jobs <- name
	}

	close(jobs)

	for range min(parallelism, len(ports)) {
		wg.Go(func() {
			for name := range jobs {
				if ctx.Err() != nil {
					return
				}

				if shardReady(ctx, ports[name]) {
					results <- name
				}
			}
		})
	}

	wg.Wait()
	close(results)

	ready := make(map[string]bool, len(results))
	for name := range results {
		ready[name] = true
	}

	return ready
}

// WaitForShardsReady polls until the named instances serve, ctx ends, or
// shardReadyTimeout elapses. Empty instanceIDs waits for every instance in world.toml.
// onProgress gets (ready, expected) on each change. It returns how many were ready when
// it stopped, so callers can report a partial start instead of claiming success.
func (r *Runtime) WaitForShardsReady(
	ctx context.Context, instanceIDs []string, onProgress func(ready, expected int),
) (int, int) {
	want := map[string]bool{}
	for _, id := range instanceIDs {
		want[id] = true
	}

	ports := make(map[string]int, len(r.cfg.WorldToml.Shards))
	for i, sh := range r.cfg.WorldToml.Shards {
		if len(want) == 0 || want[sh.InstanceID] {
			ports[sh.InstanceID] = r.probeHostPort(i)
		}
	}

	expected := len(ports)

	deadline, cancel := context.WithTimeout(ctx, shardReadyTimeout)
	defer cancel()

	last := -1

	ticker := time.NewTicker(500 * time.Millisecond)
	defer ticker.Stop()

	for {
		ready := len(probeInstances(deadline, ports))
		if deadline.Err() != nil {
			// Cancelled mid-round: every probe failed at once, so this round says nothing
			// about the shards. Report the last complete one instead of a false zero.
			return max(last, 0), expected
		}

		if ready != last {
			if onProgress != nil {
				onProgress(ready, expected)
			}

			last = ready
		}

		if ready == expected {
			return ready, expected
		}

		select {
		case <-deadline.Done():
			return ready, expected
		case <-ticker.C:
		}
	}
}
