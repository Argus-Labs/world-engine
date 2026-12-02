package root

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/cli/internal/tui/component/phasebox"
	"github.com/argus-labs/world-engine/cli/pkg/docker"
	"github.com/argus-labs/world-engine/cli/pkg/docker/service"
	worldtoml "github.com/argus-labs/world-engine/cli/pkg/toml"
)

// fakeShardBuilder is a stand-in shardBuilder for unit-testing the build path
// without a running daemon. It records every method call in arrival order so
// tests can assert pull-before-build ordering, and returns caller-configured
// results/errors.
type fakeShardBuilder struct {
	mu           sync.Mutex
	imagesToPull []string
	pulledSvcs   []service.Service
	pullErr      error
	buildErr     error
	calls        []string
}

func (f *fakeShardBuilder) ImagesToPull(_ context.Context, _ []service.Service) []string {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.calls = append(f.calls, "ImagesToPull")

	return f.imagesToPull
}

func (f *fakeShardBuilder) PullImages(_ context.Context, svcs []service.Service, _ func(docker.Progress)) error {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.calls = append(f.calls, "PullImages")
	f.pulledSvcs = append(f.pulledSvcs, svcs...)

	return f.pullErr
}

func (f *fakeShardBuilder) BuildCardinalImages(
	_ context.Context,
	_ []service.Service,
	_ func(docker.Progress),
) error {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.calls = append(f.calls, "BuildCardinalImages")

	return f.buildErr
}

func (f *fakeShardBuilder) callOrder() []string {
	f.mu.Lock()
	defer f.mu.Unlock()

	out := make([]string, len(f.calls))
	copy(out, f.calls)

	return out
}

// testShardServices builds one Cardinal shard service for the "demo" project,
// matching what BuildCmd.Run produces for a single-shard world.toml.
func testShardServices() []service.Service {
	cfg := &service.Config{WorldToml: worldtoml.Config{Project: "demo"}}

	return []service.Service{
		service.CardinalFromShard(
			cfg,
			worldtoml.Shard{ID: "game", InstanceID: "game", Path: "shards/game"},
			8081,
		),
	}
}

// TestBuildShards_ColdCachePullsBeforeBuild is the primary regression guard:
// on a cold Docker cache (ImagesToPull returns missing FROM images) the build
// path must pull those images before building, or BuildKit fails with the
// opaque "no active sessions".
func TestBuildShards_ColdCachePullsBeforeBuild(t *testing.T) {
	t.Parallel()

	ctx := context.Background()

	dash := phasebox.Start(ctx, phasebox.Plain)
	defer dash.Complete()

	fake := &fakeShardBuilder{
		imagesToPull: []string{
			"golang:1.27.4-bookworm",
			"gcr.io/distroless/base-debian12",
		},
	}

	require.NoError(t, buildShards(ctx, dash, fake, testShardServices()))

	calls := fake.callOrder()
	pullIdx := slices.Index(calls, "PullImages")
	buildIdx := slices.Index(calls, "BuildCardinalImages")

	require.GreaterOrEqual(t, pullIdx, 0, "pull must run on a cold cache")
	require.GreaterOrEqual(t, buildIdx, 0, "build must run")
	assert.Less(t, pullIdx, buildIdx, "pull must precede build (cold cache)")
}

// TestBuildShards_WarmCacheSkipsPullStillBuilds verifies that when all FROM
// images are cached (ImagesToPull returns empty) the "Image Pull" phase is
// skipped entirely — PullImages is never called — but the build still runs.
func TestBuildShards_WarmCacheSkipsPullStillBuilds(t *testing.T) {
	t.Parallel()

	ctx := context.Background()

	dash := phasebox.Start(ctx, phasebox.Plain)
	defer dash.Complete()

	fake := &fakeShardBuilder{
		imagesToPull: nil,
	}

	require.NoError(t, buildShards(ctx, dash, fake, testShardServices()))

	calls := fake.callOrder()
	assert.NotContains(t, calls, "PullImages", "pull must be skipped on a warm cache")
	assert.Contains(t, calls, "BuildCardinalImages", "build must still run on a warm cache")
}

// TestBuildShards_PullErrorPreventsBuild verifies that a pull failure stops the
// build from running.
func TestBuildShards_PullErrorPreventsBuild(t *testing.T) {
	t.Parallel()

	ctx := context.Background()

	dash := phasebox.Start(ctx, phasebox.Plain)
	defer dash.Complete()

	pullErr := errors.New("network unreachable")
	fake := &fakeShardBuilder{
		imagesToPull: []string{"golang:1.27.4-bookworm"},
		pullErr:      pullErr,
	}

	err := buildShards(ctx, dash, fake, testShardServices())
	require.Error(t, err)
	assert.ErrorIs(t, err, pullErr)
	assert.Contains(t, err.Error(), "pull build dependencies")

	calls := fake.callOrder()
	assert.NotContains(t, calls, "BuildCardinalImages",
		"build must not run after a pull failure")
}

// TestBuildShards_BuildErrorPropagates verifies a build failure is returned
// (wrapped with the build message) and not swallowed.
func TestBuildShards_BuildErrorPropagates(t *testing.T) {
	t.Parallel()

	ctx := context.Background()

	dash := phasebox.Start(ctx, phasebox.Plain)
	defer dash.Complete()

	buildErr := errors.New("docker build failed")
	fake := &fakeShardBuilder{
		imagesToPull: nil,
		buildErr:     buildErr,
	}

	err := buildShards(ctx, dash, fake, testShardServices())
	require.Error(t, err)
	assert.ErrorIs(t, err, buildErr)
	assert.Contains(t, err.Error(), "Failed to build Cardinal images")
}

// TestBuildShards_OnlyPullsCardinalServices verifies that non-Cardinal services
// (such as NATS) passed into buildShards are excluded from PullImages.
func TestBuildShards_OnlyPullsCardinalServices(t *testing.T) {
	t.Parallel()

	ctx := context.Background()

	dash := phasebox.Start(ctx, phasebox.Plain)
	defer dash.Complete()

	cfg := &service.Config{WorldToml: worldtoml.Config{Project: "demo"}}
	mixed := append(testShardServices(), service.NATS(cfg))

	fake := &fakeShardBuilder{
		imagesToPull: []string{"golang:1.27.4-bookworm"},
	}

	require.NoError(t, buildShards(ctx, dash, fake, mixed))

	require.Len(t, fake.pulledSvcs, 1)
	assert.True(t, docker.IsCardinalService(fake.pulledSvcs[0]))
}

// buildTestConfig is a world with one shard and one path-kind service, both built from source.
func buildTestConfig() *service.Config {
	return &service.Config{WorldToml: worldtoml.Config{
		Project:  "demo",
		Shards:   []worldtoml.Shard{{ID: "game", InstanceID: "game", Path: "shards/game"}},
		Services: []worldtoml.GameService{{ID: "meta", Path: "services/meta"}},
	}}
}

func TestBuildCmdServicesStampsEverySourceBuild(t *testing.T) {
	t.Parallel()

	const ldflags = "-X main.version=v1.2.3 -X main.commit=abc123"

	shared := buildTestConfig()

	svcs, err := (&BuildCmd{LDFlags: ldflags}).services(shared)
	require.NoError(t, err)

	require.Len(t, svcs, 2)
	assert.Equal(t, map[string]string{
		service.ShardPathBuildArg: "shards/game",
		service.LDFlagsBuildArg:   ldflags,
	}, svcs[0].BuildArgs, "shard")
	assert.Equal(t, map[string]string{
		service.ShardPathBuildArg: "services/meta",
		service.LDFlagsBuildArg:   ldflags,
	}, svcs[1].BuildArgs, "path-kind service")
	assert.Empty(t, shared.LDFlags, "the docker client's shared config must stay unchanged")
}
