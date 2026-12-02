package docker

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"testing"

	ocispec "github.com/opencontainers/image-spec/specs-go/v1"

	"github.com/argus-labs/world-engine/cli/pkg/docker/service"
	worldtoml "github.com/argus-labs/world-engine/cli/pkg/toml"
)

func TestHasWorldImagePrefix(t *testing.T) {
	t.Parallel()

	prefixes := []string{
		"ghcr.io/argus/world-nats:",
		"ghcr.io/argus/world-registry:",
	}

	if !hasWorldImagePrefix("ghcr.io/argus/world-nats:v1", prefixes) {
		t.Fatalf("expected tag with matching prefix to return true")
	}

	if hasWorldImagePrefix("ubuntu:latest", prefixes) {
		t.Fatalf("expected tag without matching prefix to return false")
	}
}

func TestNewClientConfig_Success(t *testing.T) {
	t.Parallel()

	tmp := t.TempDir()

	const sample = `
organization = "argus"
project = "rampage"
[[shards]]
id = "matchmaking"
`

	if err := os.WriteFile(filepath.Join(tmp, worldtoml.FileName), []byte(sample), 0o600); err != nil {
		t.Fatalf("failed to write %s: %v", worldtoml.FileName, err)
	}

	cfg, err := NewClientConfig(tmp, true)
	if err != nil {
		t.Fatalf("NewClientConfig returned error: %v", err)
	}

	if cfg.RootDir != tmp {
		t.Fatalf("expected RootDir %q, got %q", tmp, cfg.RootDir)
	}

	if !cfg.Debug {
		t.Fatalf("expected Debug to be true")
	}

	if cfg.WorldToml.Organization != "argus" || cfg.WorldToml.Project != "rampage" {
		t.Fatalf("unexpected world.toml values: %+v", cfg.WorldToml)
	}

	if cfg.NATSURL != "nats://rampage-nats:4222" {
		t.Fatalf("unexpected NATSURL %q", cfg.NATSURL)
	}
}

func TestNewClientConfig_MissingWorldToml(t *testing.T) {
	t.Parallel()

	tmp := t.TempDir()

	if _, err := NewClientConfig(tmp, false); err == nil {
		t.Fatalf("expected error when %s is missing", worldtoml.FileName)
	}
}

func TestPullOptions(t *testing.T) {
	t.Parallel()

	opts := pullOptions(ocispec.Platform{OS: "linux", Architecture: "amd64"})
	if len(opts.Platforms) != 1 || opts.Platforms[0].OS != "linux" || opts.Platforms[0].Architecture != "amd64" {
		t.Fatalf("expected platform linux/amd64, got %+v", opts.Platforms)
	}

	empty := pullOptions(ocispec.Platform{})
	if len(empty.Platforms) != 0 {
		t.Fatalf("expected no platforms for empty spec, got %+v", empty.Platforms)
	}
}

func TestCheckPullEventError(t *testing.T) {
	t.Parallel()

	eventWithDetail := pullEvent{
		ErrorDetail: &pullErrorDetail{Message: "detail-error"},
	}
	if err := checkPullEventError(eventWithDetail, "img"); err == nil {
		t.Fatalf("expected checkPullEventError to return error for errorDetail")
	}

	eventWithError := pullEvent{
		Error: "plain-error",
	}
	if err := checkPullEventError(eventWithError, "img"); err == nil {
		t.Fatalf("expected checkPullEventError to return error for error")
	}

	// No error fields should return nil.
	okEvent := pullEvent{
		Status: "downloading",
	}
	if err := checkPullEventError(okEvent, "img"); err != nil {
		t.Fatalf("expected checkPullEventError to return nil when no error fields present, got %v", err)
	}
}

func TestExtractPullPercent(t *testing.T) {
	t.Parallel()

	event := pullEvent{
		ProgressDetail: &pullProgress{
			Current: 50,
			Total:   100,
		},
	}

	percent, ok := extractPullPercent(event)
	if !ok {
		t.Fatalf("expected extractPullPercent to return ok=true")
	}

	if percent != 50 {
		t.Fatalf("expected percent to be 50, got %d", percent)
	}

	// Event without progressDetail should return ok=false.
	eventNoProgress := pullEvent{
		Status: "done",
	}

	_, ok = extractPullPercent(eventNoProgress)
	if ok {
		t.Fatalf("expected extractPullPercent to return ok=false for event without progressDetail")
	}
}

func TestIsCardinalService(t *testing.T) {
	t.Parallel()

	// A real shard, as CardinalFromShard builds it: the build pipeline selects on the
	// build target, so the fixture has to carry one.
	cfg := &service.Config{WorldToml: worldtoml.Config{Project: "demo"}}

	shard := service.CardinalFromShard(cfg, worldtoml.Shard{ID: "game", InstanceID: "game", Path: "shards/game"}, 8081)
	if !IsCardinalService(shard) {
		t.Fatalf("expected a shard to be built: %#v", shard)
	}

	if IsCardinalService(service.NATS(cfg)) {
		t.Fatal("expected a pulled image not to be built")
	}
}

func TestCardinalBuildImageNamesDedupesInOrder(t *testing.T) {
	t.Parallel()

	services := []service.Service{
		{Name: "world-game-shard", Image: "world-game-shard", BuildTarget: "runtime"},
		{Name: "world-game-2-shard", Image: "world-game-shard", BuildTarget: "runtime"},
		{Name: "world-chat-shard", Image: "world-chat-shard", BuildTarget: "runtime"},
		service.NATS(&service.Config{}),
	}

	names := CardinalBuildImageNames(services)

	want := []string{"world-game-shard", "world-chat-shard"}
	if len(names) != len(want) {
		t.Fatalf("expected %d image names, got %d: %#v", len(want), len(names), names)
	}

	for i := range want {
		if names[i] != want[i] {
			t.Fatalf("expected image %d to be %q, got %q", i, want[i], names[i])
		}
	}
}

func TestBuildCardinalImages_NoCardinalServices(t *testing.T) {
	t.Parallel()

	c := &Client{cfg: &service.Config{RootDir: t.TempDir()}, logger: slog.New(slog.DiscardHandler)}
	// NATS is a pulled image, so BuildCardinalImages should be a no-op.
	natsSvc := service.NATS(&service.Config{})

	if err := c.BuildCardinalImages(context.Background(), []service.Service{natsSvc}, nil); err != nil {
		t.Fatalf("expected no error when there are no Cardinal services, got %v", err)
	}
}

func TestBuildCardinalImages_MissingShardPath(t *testing.T) {
	t.Parallel()

	c := &Client{cfg: &service.Config{RootDir: t.TempDir()}, logger: slog.New(slog.DiscardHandler)}

	cardinalSvc := service.Service{
		Name:        "cardinal-shard",
		BuildTarget: "runtime",
		// BuildArgs intentionally missing SHARD_PATH.
		BuildArgs: map[string]string{},
	}

	if err := c.BuildCardinalImages(context.Background(), []service.Service{cardinalSvc}, nil); err == nil {
		t.Fatalf("expected error when Cardinal service is missing SHARD_PATH build arg")
	}
}

func TestShardBuildArgsForwardsLDFlags(t *testing.T) {
	t.Parallel()

	ldflags := "-X main.version=v1.2.3 -X main.commit=abc123"
	args := (&shardBuild{shardPath: "shards/game", ldflags: ldflags}).buildArgs()

	want := map[string]string{
		"SHARD_PATH":            "shards/game",
		"GO_IMAGE":              service.GoBuilderImage,
		service.LDFlagsBuildArg: ldflags,
	}
	if len(args) != len(want) {
		t.Fatalf("got %d build args, want %d: %v", len(args), len(want), args)
	}

	for k, v := range want {
		if args[k] == nil || *args[k] != v {
			t.Fatalf("build arg %s = %v, want %q", k, args[k], v)
		}
	}
}

func TestShardBuildArgsDefaultsLDFlagsToEmpty(t *testing.T) {
	t.Parallel()

	args := (&shardBuild{shardPath: "shards/game"}).buildArgs()

	if got := args[service.LDFlagsBuildArg]; got == nil || *got != "" {
		t.Fatalf("build arg %s = %v, want empty", service.LDFlagsBuildArg, got)
	}
}

// A path-kind [[services]] entry builds from project source, so the build pipeline must
// pick it up. Selecting by role instead silently skipped it and `world start` then tried
// to pull an image that only ever exists locally.
func TestIsCardinalService_IncludesPathKindGameServices(t *testing.T) {
	t.Parallel()

	cfg := &service.Config{WorldToml: worldtoml.Config{Project: "demo"}}
	built := service.GameServiceFromConfig(cfg, worldtoml.GameService{ID: "meta", Path: "services/meta"})
	pulled := service.GameServiceFromConfig(cfg, worldtoml.GameService{ID: "db", Image: "postgres:16"})

	if !IsCardinalService(built) {
		t.Fatalf("path-kind service must be built: %#v", built)
	}

	if IsCardinalService(pulled) {
		t.Fatalf("image-kind service must not be built: %#v", pulled)
	}

	if names := CardinalBuildImageNames(
		[]service.Service{built, pulled},
	); len(names) != 1 ||
		names[0] != "demo-meta-service" {
		t.Fatalf("build image names = %v, want just the path-kind service", names)
	}
}

// The project label arrived after the image label, so purge has to recognise images an
// older CLI built — by name — without ever matching another project's.
func TestOwnsBuiltImage(t *testing.T) {
	t.Parallel()

	owned := map[string]struct{}{"demo-game-shard": {}, "demo-meta-service": {}}

	cases := map[string]struct {
		labels map[string]string
		want   bool
	}{
		"this project, labelled": {
			map[string]string{service.ProjectLabel: "demo", service.CardinalImageNameLabel: "demo-game-shard"}, true,
		},
		"another project, labelled": {
			map[string]string{service.ProjectLabel: "other", service.CardinalImageNameLabel: "other-game-shard"}, false,
		},
		"legacy image of this project": {
			map[string]string{service.CardinalImageNameLabel: "demo-game-shard"}, true,
		},
		"legacy path-kind service of this project": {
			map[string]string{service.CardinalImageNameLabel: "demo-meta-service"}, true,
		},
		"legacy image of another project": {
			map[string]string{service.CardinalImageNameLabel: "other-game-shard"}, false,
		},
		"no labels at all": {map[string]string{}, false},
		// A labelled image wins on the label even when the name happens to collide.
		"another project whose image name we also build": {
			map[string]string{service.ProjectLabel: "other", service.CardinalImageNameLabel: "demo-game-shard"}, false,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			if got := ownsBuiltImage(tc.labels, "demo", owned); got != tc.want {
				t.Fatalf("ownsBuiltImage(%v) = %v, want %v", tc.labels, got, tc.want)
			}
		})
	}
}

// Build and pull fan-outs classify a sibling's cancellation fallout as canceled, not as
// the item's own failure.
func TestItemErrReportsFalloutAsCanceled(t *testing.T) {
	t.Parallel()

	own := errors.New("exit code: 1")

	gctx, cancel := context.WithCancelCause(context.Background())
	if got := itemErr(gctx, own); !errors.Is(got, own) {
		t.Fatalf("live group: want the item's own error, got %v", got)
	}

	cancel(errors.New("sibling failed"))

	if got := itemErr(gctx, own); !errors.Is(got, context.Canceled) {
		t.Fatalf("canceled group: want context.Canceled, got %v", got)
	}
}
