package local

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	cerrdefs "github.com/containerd/errdefs"
	"github.com/moby/moby/api/types/network"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/cli/internal/docker"
	"github.com/argus-labs/world-engine/cli/internal/docker/service"
	"github.com/argus-labs/world-engine/cli/internal/status"
	"github.com/argus-labs/world-engine/cli/internal/worldtoml"
)

func TestShardAPIURLMatchesChartPath(t *testing.T) {
	got := ShardAPIURL("my-game", "gameplay-2")
	if got != "http://localhost:8080/my-game/gameplay-2" {
		t.Fatalf("url = %q", got)
	}
}

func TestPoolPhase(t *testing.T) {
	run := status.Instance{Phase: "running"}
	exited := status.Instance{Phase: "exited"}

	cases := map[string]status.Pool{
		"NotDeployed": {PoolSize: 2},
		"Stopped":     {PoolSize: 1, Instances: []status.Instance{exited}},
		"Running":     {PoolSize: 2, Instances: []status.Instance{run, run}},
		"Partial":     {PoolSize: 2, Instances: []status.Instance{run, exited}},
	}
	for want, p := range cases {
		if got := poolPhase(p); got != want {
			t.Errorf("%v: phase = %q, want %q", p, got, want)
		}
	}
}

func TestPlatformContainersAndShardServices(t *testing.T) {
	cfg := &service.Config{WorldToml: worldtoml.Config{
		Organization: "o",
		Project:      "g",
		Shards: []worldtoml.Shard{
			{ID: "a", InstanceID: "a"},
			{ID: "a", InstanceID: "a-2"},
			{ID: "b", InstanceID: "b"},
		},
		Services: []worldtoml.GameService{{ID: "meta", Path: "x"}},
	}}
	r := New(nil, cfg)
	want := []string{"g-nats", "g-db", "g-meta-service"}

	got := r.PlatformContainers()
	if len(got) != len(want) {
		t.Fatalf("platform = %v", got)
	}

	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("platform = %v, want %v", got, want)
		}
	}

	a := r.shardServices("a")
	if len(a) != 2 || a[1].Name != "g-a-2-shard" ||
		a[1].PortBindings[network.MustParsePort("8080/tcp")][0].HostPort != "8082" {
		t.Fatalf("shard a services = %+v", a)
	}

	if b := r.shardServices(
		"b",
	); len(b) != 1 ||
		b[0].PortBindings[network.MustParsePort("8080/tcp")][0].HostPort != "8083" {
		t.Fatalf("shard b services = %+v", b)
	}

	if len(r.shardServices("nope")) != 0 {
		t.Fatal("unknown shard must have no services")
	}
}

func TestRefreshRoutesIsStaticFromWorldToml(t *testing.T) {
	cfg := &service.Config{WorldToml: worldtoml.Config{
		Organization: "argus", Project: "g",
		Shards: []worldtoml.Shard{{ID: "a", InstanceID: "a"}, {ID: "a", InstanceID: "a-2"}},
	}}

	r := New(nil, cfg)
	if err := r.RefreshRoutes(context.Background()); err != nil {
		t.Fatal(err)
	}

	got := r.Routes()
	// Both prefixes the chart routes: the one clients dial, and the org-prefixed one kept
	// while the world has an organization.
	want := map[string]string{
		"g/a": "127.0.0.1:8081", "g/a-2": "127.0.0.1:8082",
		"argus/g/a": "127.0.0.1:8081", "argus/g/a-2": "127.0.0.1:8082",
	}
	if len(got) != len(want) {
		t.Fatalf("routes = %v, want %d entries", got, len(want))
	}

	for key, host := range want {
		if got[key] == nil || got[key].Host != host {
			t.Fatalf("route %q = %v, want host %s", key, got[key], host)
		}
	}
}

// A producer pushes its tail into entries and returns at once, so errCh is ready while
// lines are still buffered; none of them may be lost — the end of the log is where a
// crash on boot shows.
func TestPumpLogsDrainsWhatProducersLeftBuffered(t *testing.T) {
	for _, producers := range []int{1, 3} {
		entries := make(chan docker.LogEntry, 64)
		errCh := make(chan error, producers)

		for i := range 10 {
			entries <- docker.LogEntry{Container: "c", Line: strconv.Itoa(i)}
		}

		for range producers {
			errCh <- nil
		}

		var got []string

		err := pumpLogs(context.Background(), entries, errCh, producers, false, func(e docker.LogEntry) {
			got = append(got, e.Line)
		})
		if err != nil || len(got) != 10 {
			t.Fatalf("producers=%d: err=%v, delivered %d/10 lines", producers, err, len(got))
		}
	}
}

func TestPumpLogsSurfacesAProducerError(t *testing.T) {
	entries := make(chan docker.LogEntry, 1)

	errCh := make(chan error, 2)
	errCh <- errors.New("boom")

	err := pumpLogs(context.Background(), entries, errCh, 2, false, func(docker.LogEntry) {})
	if err == nil || err.Error() != "boom" {
		t.Fatalf("err = %v, want the producer's error", err)
	}

	notFound := fmt.Errorf("logs for x: %w", cerrdefs.ErrNotFound)
	errCh <- notFound

	errCh <- nil

	if err := pumpLogs(context.Background(), entries, errCh, 2, false, func(docker.LogEntry) {}); err != nil {
		t.Fatalf("a missing container is an empty stream, got %v", err)
	}

	errCh <- notFound

	err = pumpLogs(context.Background(), entries, errCh, 1, true, func(docker.LogEntry) {})
	if !errors.Is(err, ErrContainerNotFound) {
		t.Fatalf("with missingIsError a missing container is ErrContainerNotFound, got %v", err)
	}
	// Still reported once the context is over, unlike other producer errors.
	done, cancel := context.WithCancel(context.Background())
	cancel()

	errCh <- notFound

	err = pumpLogs(done, entries, errCh, 1, true, func(docker.LogEntry) {})
	if !errors.Is(err, ErrContainerNotFound) {
		t.Fatalf("missing container with ctx over = %v, want ErrContainerNotFound", err)
	}

	errCh <- errors.New("boom")

	if err := pumpLogs(done, entries, errCh, 1, true, func(docker.LogEntry) {}); err != nil {
		t.Fatalf("other errors are swallowed once ctx is over, got %v", err)
	}
}

// A reload from a process that does not serve the edge must not move or add an instance:
// the `world start` process built its routes from the original world.toml.
func TestLayoutMismatch(t *testing.T) {
	shards := []worldtoml.Shard{
		{ID: "game", InstanceID: "game"}, {ID: "game", InstanceID: "game-2"}, {ID: "chat", InstanceID: "chat"},
	}
	if err := layoutMismatch(shards, nil); err != nil {
		t.Fatalf("nothing deployed yet: %v", err)
	}

	same := map[string]int{"game": 8081, "game-2": 8082, "chat": 8083}
	if err := layoutMismatch(shards, same); err != nil {
		t.Fatalf("unchanged layout: %v", err)
	}
	// Before pool_size was raised, chat held 8082; a reload would move it under game-2's route.
	moved := map[string]int{"game": 8081, "chat": 8082}

	err := layoutMismatch(shards, moved)
	if err == nil || !strings.Contains(err.Error(), "game-2") {
		t.Fatalf("err = %v, want the added instance named", err)
	}

	shifted := map[string]int{"game": 8081, "game-2": 8083, "chat": 8082}

	err = layoutMismatch(shards, shifted)
	if err == nil || !strings.Contains(err.Error(), "would move") {
		t.Fatalf("err = %v, want a moved instance refused", err)
	}
}

// fakeLister is a stand-in containerLister for IsRunning, mirroring the
// dockerImageClient fake in internal/docker: it serves a fixed container population
// so the running-world detection can be exercised without a live daemon.
type fakeLister struct {
	containers []docker.ContainerSummary
	err        error
}

func (f fakeLister) ListProjectContainers(_ context.Context, _ string) ([]docker.ContainerSummary, error) {
	return f.containers, f.err
}

func cs(state, role string) docker.ContainerSummary {
	return docker.ContainerSummary{
		Name:   role + "-" + state,
		State:  state,
		Labels: map[string]string{service.RoleLabel: role},
	}
}

// natsRunning is what IsRunning uses to tell a reload target from a stopped
// world: the platform (NATS), not the shards, is what a `world start` left
// behind. Pin every case the reload guard depends on.
func TestNatsRunning(t *testing.T) {
	cases := map[string]struct {
		containers []docker.ContainerSummary
		want       bool
	}{
		"empty (purged or never started)": {nil, false},
		"only shards, no NATS":            {[]docker.ContainerSummary{cs("running", service.RoleShard)}, false},
		"stopped NATS after world stop":   {[]docker.ContainerSummary{cs("exited", service.RoleNATS)}, false},
		"running NATS":                    {[]docker.ContainerSummary{cs("running", service.RoleNATS)}, true},
		"running shards but stopped NATS (platform down, the bug scenario)": {
			[]docker.ContainerSummary{cs("running", service.RoleShard), cs("exited", service.RoleNATS)}, false,
		},
		"stopped shards but running NATS (platform up, shards crashed — reload should proceed)": {
			[]docker.ContainerSummary{cs("exited", service.RoleShard), cs("running", service.RoleNATS)}, true,
		},
		"DB and service present, NATS down": {
			[]docker.ContainerSummary{
				cs("running", service.RoleDB),
				cs("running", service.RoleService),
				cs("exited", service.RoleNATS),
			},
			false,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			if got := natsRunning(tc.containers); got != tc.want {
				t.Fatalf("natsRunning = %v, want %v", got, tc.want)
			}
		})
	}
}

// isPlatformRunning ties the lister call to natsRunning: a stopped world's
// container list yields not-running, a running NATS yields running, and a
// daemon failure surfaces.
func TestIsPlatformRunning(t *testing.T) {
	ctx := context.Background()
	// A stopped world: containers present but NATS exited -> not running, no error.
	running, err := isPlatformRunning(
		ctx,
		fakeLister{containers: []docker.ContainerSummary{cs("exited", service.RoleNATS)}},
		"demo",
	)
	if err != nil || running {
		t.Fatalf("stopped world: running=%v err=%v, want false/nil", running, err)
	}
	// A running world: NATS up -> running.
	running, err = isPlatformRunning(
		ctx,
		fakeLister{containers: []docker.ContainerSummary{cs("running", service.RoleNATS)}},
		"demo",
	)
	if err != nil || !running {
		t.Fatalf("running world: running=%v err=%v, want true/nil", running, err)
	}
	// A purged world: no containers at all -> not running, no error.
	running, err = isPlatformRunning(ctx, fakeLister{containers: nil}, "demo")
	if err != nil || running {
		t.Fatalf("purged world: running=%v err=%v, want false/nil", running, err)
	}
	// A daemon failure surfaces as an error so the guard can wrap it rather
	// than silently treating the world as stopped.
	listErr := errors.New("cannot connect to docker endpoint")

	running, err = isPlatformRunning(ctx, fakeLister{err: listErr}, "demo")
	if err == nil || running {
		t.Fatalf("daemon error: running=%v err=%v, want false/non-nil", running, err)
	}
}

// deadSocketDockerClient builds a Docker client aimed at a nonexistent socket, so any
// daemon call fails with an error instead of needing a running Docker.
func deadSocketDockerClient(t *testing.T) *docker.Client {
	t.Helper()
	t.Setenv("DOCKER_HOST", "unix:///nonexistent/docker.sock")

	cfg := &service.Config{WorldToml: worldtoml.Config{Project: "demo"}}

	dc, err := docker.NewClient(cfg, nil)
	if err != nil {
		t.Fatalf("docker client: %v", err)
	}

	t.Cleanup(func() { _ = dc.Close() })

	return dc
}

func TestStartStopEdge_TracksOwnershipAndCheckLayoutGuard(t *testing.T) {
	r := New(deadSocketDockerClient(t), &service.Config{WorldToml: worldtoml.Config{Project: "demo"}})
	r.SetEdgeAddr("127.0.0.1:0")

	errCh, err := r.StartEdge(context.Background())
	require.NoError(t, err)
	t.Cleanup(r.StopEdge)

	// Calling StartEdge while already running is idempotent and returns the same channel.
	errCh2, err := r.StartEdge(context.Background())
	require.NoError(t, err)
	assert.Equal(t, errCh, errCh2)

	// While this runtime owns the edge, CheckLayout short-circuits without hitting Docker.
	require.NoError(t, r.CheckLayout(context.Background()))

	// StopEdge immediately releases ownership so CheckLayout resumes guarding against the dead socket.
	r.StopEdge()
	assert.False(t, r.servesEdge())
	assert.Error(t, r.CheckLayout(context.Background()))

	// A second StopEdge is a harmless no-op.
	r.StopEdge()
	assert.False(t, r.servesEdge())
}

func TestCheckRunning(t *testing.T) {
	t.Parallel()

	assert.NoError(t, checkRunning(true, nil))

	err := checkRunning(false, nil)
	require.Error(t, err)
	assert.Equal(t, "world is not running — start it with `world start`", err.Error())

	cause := errors.New("cannot connect to docker endpoint")
	err = checkRunning(false, cause)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "check world status")
	assert.ErrorIs(t, err, cause)
}

func TestPurgeShard(t *testing.T) {
	t.Parallel()

	t.Run("undeploys before wiping instances and reports steps", func(t *testing.T) {
		t.Parallel()

		var (
			calls []string
			steps []string
		)

		undeploy := func(_ context.Context, shardID string) error {
			calls = append(calls, "undeploy:"+shardID)
			return nil
		}
		wipe := func(_ context.Context, instanceID string) error {
			calls = append(calls, "wipe:"+instanceID)
			return nil
		}

		err := purgeShard(context.Background(), undeploy, wipe, "game", []string{"game", "game-2"}, func(step string) {
			steps = append(steps, step)
		})
		require.NoError(t, err)
		assert.Equal(t, []string{"undeploy:game", "wipe:game", "wipe:game-2"}, calls)
		assert.Equal(t, []string{"undeploying", "wiping state for game", "wiping state for game-2"}, steps)
	})

	t.Run("undeploy failure short-circuits before wipe", func(t *testing.T) {
		t.Parallel()

		cause := errors.New("docker down")
		wiped := false
		undeploy := func(context.Context, string) error { return cause }
		wipe := func(context.Context, string) error {
			wiped = true
			return nil
		}

		err := purgeShard(context.Background(), undeploy, wipe, "game", []string{"game"}, nil)
		require.ErrorIs(t, err, cause)
		assert.False(t, wiped, "wipe must not run when undeploy failed")
	})

	t.Run("real wipe failure is not masked by sibling context.Canceled", func(t *testing.T) {
		t.Parallel()

		realErr := errors.New("nats stream delete failed")
		undeploy := func(context.Context, string) error { return nil }
		wipe := func(_ context.Context, instanceID string) error {
			if instanceID == "game" {
				return realErr
			}

			return context.Canceled
		}

		err := purgeShard(context.Background(), undeploy, wipe, "game", []string{"game", "game-2"}, nil)
		require.ErrorIs(t, err, realErr)
		assert.NotErrorIs(t, err, context.Canceled,
			"context.Canceled on a sibling instance must not poison a real wipe failure")
	})

	t.Run("cancel-only wipe returns context.Canceled", func(t *testing.T) {
		t.Parallel()

		undeploy := func(context.Context, string) error { return nil }
		wipe := func(context.Context, string) error { return context.Canceled }

		err := purgeShard(context.Background(), undeploy, wipe, "game", []string{"game", "game-2"}, nil)
		require.ErrorIs(t, err, context.Canceled)
	})
}

type fakeLogStreamer struct {
	fn func(ctx context.Context, name string, out chan<- docker.LogEntry) error
}

func (f fakeLogStreamer) StreamContainerLogs(
	ctx context.Context, name string, _ int, _ bool, out chan<- docker.LogEntry,
) error {
	return f.fn(ctx, name, out)
}

// When one shard stream fails early, streamShardLogs must cancel and wait for every
// sibling producer before closing out and returning.
func TestStreamShardLogsJoinsSiblingProducersOnEarlyError(t *testing.T) {
	t.Parallel()

	var siblingStopped atomic.Bool

	siblingStarted := make(chan struct{})
	boom := errors.New("stream broken")

	streamer := fakeLogStreamer{
		fn: func(ctx context.Context, name string, _ chan<- docker.LogEntry) error {
			if strings.HasSuffix(name, "-a-shard") {
				<-siblingStarted
				return boom
			}

			close(siblingStarted)
			<-ctx.Done()
			siblingStopped.Store(true)

			return ctx.Err()
		},
	}

	shards := []worldtoml.Shard{
		{ID: "a", InstanceID: "a"},
		{ID: "b", InstanceID: "b"},
	}

	out := make(chan status.LogLine, 4)

	err := streamShardLogs(t.Context(), streamer, "demo", shards, status.LogsOpts{Follow: true}, out)
	require.ErrorIs(t, err, boom)
	assert.True(t, siblingStopped.Load(), "sibling producer must finish before streamShardLogs returns")
}

func TestOrphanedShard(t *testing.T) {
	t.Parallel()

	shards := []worldtoml.Shard{
		{ID: "game", InstanceID: "game"},
		{ID: "game", InstanceID: "game-2"},
	}
	shard := func(instance string) docker.ContainerSummary {
		return docker.ContainerSummary{
			Name:   "p-" + instance,
			Labels: service.Labels("p", service.RoleShard, "game", instance),
		}
	}

	cases := []struct {
		name string
		c    docker.ContainerSummary
		want bool
	}{
		{"known instance", shard("game"), false},
		{"known pool instance", shard("game-2"), false},
		{"removed instance", shard("old"), true},
		{"pool shrunk", shard("game-3"), true},
		{"stopped orphan", docker.ContainerSummary{
			Name: "p-old", State: "exited", Labels: service.Labels("p", service.RoleShard, "game", "old"),
		}, true},
		{"service is never a shard", docker.ContainerSummary{
			Name: "p-meta-service", Labels: service.Labels("p", service.RoleService, "", "meta"),
		}, false},
		{"nats is never a shard", docker.ContainerSummary{
			Name: "p-nats", Labels: service.Labels("p", service.RoleNATS, "", ""),
		}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			if got := orphanedShard(shards)(tc.c); got != tc.want {
				t.Fatalf("orphanedShard = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestOrphanedShard_EmptyWorldTomlMatchesEveryShard(t *testing.T) {
	t.Parallel()

	c := docker.ContainerSummary{Labels: service.Labels("p", service.RoleShard, "game", "game")}
	if !orphanedShard(nil)(c) {
		t.Fatal("with no shards declared every shard container is an orphan")
	}
}

type fakeInspector struct {
	ports map[string]int
	errs  map[string]error
}

func (f fakeInspector) WorldHostPort(_ context.Context, name string) (int, error) {
	if err, ok := f.errs[name]; ok {
		return 0, err
	}

	return f.ports[name], nil
}

// twoShardContainers is the shared two-shard container list for the collectShardPorts
// and CheckLayout cancel tests: shard and instance IDs differ so using ShardIDLabel
// would fail the test.
var twoShardContainers = []docker.ContainerSummary{
	{Name: "p-game", Labels: service.Labels("p", service.RoleShard, "game", "game-0")},
	{Name: "p-chat", Labels: service.Labels("p", service.RoleShard, "chat", "chat-0")},
}

// twoShardConfig is the shared shard config for the CheckLayout tests.
var twoShardConfig = []worldtoml.Shard{
	{ID: "game", InstanceID: "game-0"},
	{ID: "chat", InstanceID: "chat-0"},
}

func twoShardInspector(secondErr error) fakeInspector {
	return fakeInspector{
		ports: map[string]int{"p-game": service.ShardHostPort(0)},
		errs:  map[string]error{"p-chat": secondErr},
	}
}

// Cancellation must escape before layoutMismatch compares a partial port map; other
// inspect failures retain the existing skip behavior.
func TestCollectShardPorts(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name         string
		secondErr    error
		wantCanceled bool
		wantPorts    map[string]int
	}{
		{"bare cancel", context.Canceled, true, nil},
		{"wrapped cancel", fmt.Errorf("inspect p-chat: %w", context.Canceled), true, nil},
		{
			"non-cancel inspect error",
			errors.New("container removed between list and inspect"),
			false,
			map[string]int{"game-0": service.ShardHostPort(0)},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			inspector := twoShardInspector(tc.secondErr)

			ports, err := collectShardPorts(context.Background(), twoShardContainers, inspector)
			if tc.wantCanceled {
				require.ErrorIs(t, err, context.Canceled)
				assert.Nil(t, ports, "a canceled inspect must not return a partial map")
			} else {
				require.NoError(t, err)
				assert.Equal(t, tc.wantPorts, ports)
			}
		})
	}
}

// A canceled inspect must not be reported as an instance added to world.toml.
func TestCheckLayout_CancelMidInspect(t *testing.T) {
	t.Parallel()

	inspector := twoShardInspector(context.Canceled)
	err := checkLayout(context.Background(), fakeLister{containers: twoShardContainers}, inspector, "p", twoShardConfig)
	require.ErrorIs(t, err, context.Canceled)
}

// TestCheckLayout_LayoutComparison drives checkLayout through the fake lister
// and inspector so a matching layout returns nil and a real mismatch returns
// the comparator's error; this verifies checkLayout still calls layoutMismatch
// after the cancel early return.
func TestCheckLayout_LayoutComparison(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name    string
		ports   map[string]int
		wantErr string
	}{
		{
			"matching layout",
			map[string]int{"p-game": service.ShardHostPort(0), "p-chat": service.ShardHostPort(1)},
			"",
		},
		{
			"moved instance",
			map[string]int{"p-game": service.ShardHostPort(0), "p-chat": service.ShardHostPort(2)},
			"would move",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			inspector := fakeInspector{ports: tc.ports}

			err := checkLayout(
				context.Background(),
				fakeLister{containers: twoShardContainers},
				inspector,
				"p",
				twoShardConfig,
			)
			if tc.wantErr == "" {
				require.NoError(t, err)
			} else {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tc.wantErr)
			}
		})
	}
}

// StopEdge must wait until the TCP listener closes so an immediate StartEdge on
// the same address never fails with "address already in use".
func TestStartStopEdge_RebindsImmediately(t *testing.T) {
	t.Parallel()

	probe, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)

	addr := probe.Addr().String()
	require.NoError(t, probe.Close())

	r := New(nil, &service.Config{WorldToml: worldtoml.Config{Project: "edge-rebind"}})
	r.SetEdgeAddr(addr)
	t.Cleanup(r.StopEdge)

	for range 20 {
		_, err := r.StartEdge(context.Background())
		require.NoError(t, err)
		r.StopEdge()
	}
}
