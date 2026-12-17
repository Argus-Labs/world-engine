package local

import (
	"cmp"
	"context"
	"fmt"
	"math"
	"net/http"
	"slices"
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

// Status reports every pool: those in world.toml (so undeployed ones show as
// NotDeployed) and any other shard container carrying the project label, so a
// runtime opened without world.toml still sees what is running.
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
		if err := ctx.Err(); err != nil {
			return nil, err
		}

		if c.Labels[service.RoleLabel] != service.RoleShard {
			continue
		}

		inst, hostPort, err := r.inspectShardInstance(ctx, c, now)
		if err != nil {
			return nil, err
		}

		if hostPort > 0 {
			ports[inst.Runtime] = hostPort
		}

		p := pool(c.Labels[service.ShardIDLabel])
		p.Instances = append(p.Instances, inst)
	}

	ready := probeInstances(ctx, ports)
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	finalizePools(out, declared, ready)

	return out, nil
}

func (r *Runtime) inspectShardInstance(
	ctx context.Context,
	c docker.ContainerSummary,
	now time.Time,
) (status.Instance, int, error) {
	inst := status.Instance{Name: c.Labels[service.InstanceLabel], Runtime: c.Name, Phase: c.State}

	st, err := r.docker.ContainerState(ctx, c.Name)
	if err != nil {
		if ctx.Err() != nil {
			return status.Instance{}, 0, ctx.Err()
		}

		return inst, 0, nil
	}

	inst.RestartCount = clampInt32(st.RestartCount)
	if st.Running && !st.StartedAt.IsZero() {
		inst.Age = humanDuration(now.Sub(st.StartedAt))
	}

	hostPort := 0
	if st.Running && st.WorldHostPort > 0 {
		hostPort = st.WorldHostPort
	}

	return inst, hostPort, nil
}

func finalizePools(pools []status.Pool, declared map[string]int32, ready map[string]bool) {
	for i := range pools {
		for j := range pools[i].Instances {
			inst := &pools[i].Instances[j]
			inst.Ready = ready[inst.Runtime]
		}

		slices.SortFunc(pools[i].Instances, func(a, b status.Instance) int {
			return cmp.Compare(a.Name, b.Name)
		})

		pools[i].PoolSize = max(declared[pools[i].ShardID], clampInt32(len(pools[i].Instances)))
		pools[i].Phase = poolPhase(pools[i])
	}
}

func clampInt32(n int) int32 {
	if n < 0 {
		return 0
	}

	if n > math.MaxInt32 {
		return math.MaxInt32
	}

	return int32(n)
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
