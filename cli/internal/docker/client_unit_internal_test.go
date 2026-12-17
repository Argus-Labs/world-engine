package docker

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	ocispec "github.com/opencontainers/image-spec/specs-go/v1"

	"github.com/argus-labs/world-engine/cli/internal/docker/service"
	"github.com/argus-labs/world-engine/cli/internal/worldtoml"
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
project = "example"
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

	if cfg.WorldToml.Organization != "argus" || cfg.WorldToml.Project != "example" {
		t.Fatalf("unexpected world.toml values: %+v", cfg.WorldToml)
	}

	if cfg.NATSURL != "nats://example-nats:4222" {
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

func TestIsWorldService(t *testing.T) {
	t.Parallel()

	// A real shard, as WorldFromShard builds it: the build pipeline selects on the
	// build target, so the fixture has to carry one.
	cfg := &service.Config{WorldToml: worldtoml.Config{Project: "demo"}}

	shard := service.WorldFromShard(cfg, worldtoml.Shard{ID: "game", InstanceID: "game", Path: "shards/game"}, 0)
	if !IsWorldService(shard) {
		t.Fatalf("expected a shard to be built: %#v", shard)
	}

	if IsWorldService(service.NATS(cfg)) {
		t.Fatal("expected a pulled image not to be built")
	}
}

func TestWorldBuildImageNamesDedupesInOrder(t *testing.T) {
	t.Parallel()

	services := []service.Service{
		{Name: "world-game-shard", Image: "world-game-shard", BuildTarget: "runtime"},
		{Name: "world-game-2-shard", Image: "world-game-shard", BuildTarget: "runtime"},
		{Name: "world-chat-shard", Image: "world-chat-shard", BuildTarget: "runtime"},
		service.NATS(&service.Config{}),
	}

	names := WorldBuildImageNames(services)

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

func TestBuildWorldImages_NoWorldServices(t *testing.T) {
	t.Parallel()

	c := &Client{cfg: &service.Config{RootDir: t.TempDir()}, logger: slog.New(slog.DiscardHandler)}
	// NATS is a pulled image, so BuildWorldImages should be a no-op.
	natsSvc := service.NATS(&service.Config{})

	if err := c.BuildWorldImages(t.Context(), []service.Service{natsSvc}, nil); err != nil {
		t.Fatalf("expected no error when there are no World services, got %v", err)
	}
}

func TestBuildWorldImages_MissingShardPath(t *testing.T) {
	t.Parallel()

	c := &Client{cfg: &service.Config{RootDir: t.TempDir()}, logger: slog.New(slog.DiscardHandler)}

	worldSvc := service.Service{
		Name:        "world-shard",
		BuildTarget: "runtime",
		// BuildArgs intentionally missing SHARD_PATH.
		BuildArgs: map[string]string{},
	}

	if err := c.BuildWorldImages(t.Context(), []service.Service{worldSvc}, nil); err == nil {
		t.Fatalf("expected error when World service is missing SHARD_PATH build arg")
	}
}

// derefArgs flattens ImageBuildOptions-style build args for comparison.
func derefArgs(t *testing.T, args map[string]*string) map[string]string {
	t.Helper()

	out := make(map[string]string, len(args))
	for k, v := range args {
		if v == nil {
			t.Fatalf("build arg %s is nil", k)
		}

		out[k] = *v
	}

	return out
}

// pooledShardServices is one shard with two pool instances, plus NATS, the way world.toml
// expands a pool_size of 2, with ldflags set on the shard instances as world build does.
func pooledShardServices(ldflags string) []service.Service {
	cfg := &service.Config{WorldToml: worldtoml.Config{Project: "demo"}}
	svcs := []service.Service{
		service.WorldFromShard(cfg, worldtoml.Shard{ID: "game", InstanceID: "game", Path: "shards/game"}, 0),
		service.WorldFromShard(cfg, worldtoml.Shard{ID: "game", InstanceID: "game-2", Path: "shards/game"}, 1),
		service.NATS(cfg),
	}

	for i := range svcs[:2] {
		svcs[i].BuildArgs[service.LDFlagsBuildArg] = ldflags
	}

	return svcs
}

func TestGroupShardBuildsForwardsServiceBuildArgs(t *testing.T) {
	t.Parallel()

	const ldflags = "-X main.version=v1.2.3 -X main.commit=abc123"

	builds, order, err := groupShardBuilds(pooledShardServices(ldflags))
	if err != nil {
		t.Fatalf("groupShardBuilds: %v", err)
	}

	if len(order) != 1 || len(builds[order[0]].containers) != 2 {
		t.Fatalf("expected one build shared by both pool instances, got order %v", order)
	}

	got := derefArgs(t, builds[order[0]].buildArgs())
	want := map[string]string{
		service.ShardPathBuildArg: "shards/game",
		service.GoImageBuildArg:   service.GoBuilderImage,
		service.LDFlagsBuildArg:   ldflags,
	}

	if !maps.Equal(got, want) {
		t.Fatalf("build args = %v, want %v", got, want)
	}
}

func TestGroupShardBuildsTrimsShardPath(t *testing.T) {
	t.Parallel()

	svc := service.Service{
		Name:        "demo-game-shard",
		BuildTarget: "runtime",
		BuildArgs:   map[string]string{service.ShardPathBuildArg: "./shards/game"},
	}

	builds, order, err := groupShardBuilds([]service.Service{svc})
	if err != nil {
		t.Fatalf("groupShardBuilds: %v", err)
	}

	if got := *builds[order[0]].buildArgs()[service.ShardPathBuildArg]; got != "shards/game" {
		t.Fatalf("SHARD_PATH = %q, want %q", got, "shards/game")
	}

	if got := svc.BuildArgs[service.ShardPathBuildArg]; got != "./shards/game" {
		t.Fatalf("input service's SHARD_PATH = %q, want it left as %q", got, "./shards/game")
	}
}

// BuildKit drops a build arg the Dockerfile does not declare with only a warning, and an
// ARG above the first FROM is global: FROM lines see it, but the builder's RUN does not.
// A renamed constant or a moved ARG would silently stop the value reaching go build.
func TestWorldDockerfileDeclaresEveryBuildArg(t *testing.T) {
	t.Parallel()

	global := make(map[string]bool)
	builder := make(map[string]bool)
	stage := global

	// Instructions are case-insensitive; ARG names are not.
	for line := range strings.Lines(string(worldDockerfile)) {
		line = strings.TrimSpace(line)

		lower := strings.ToLower(line)
		if strings.HasPrefix(lower, "from ") {
			stage = nil
			if strings.HasSuffix(lower, " as builder") {
				stage = builder
			}

			continue
		}

		if strings.HasPrefix(lower, "arg ") && stage != nil {
			name, _, _ := strings.Cut(strings.TrimSpace(line[len("arg "):]), "=")
			stage[name] = true
		}
	}

	builds, order, err := groupShardBuilds(pooledShardServices("-s -w"))
	if err != nil {
		t.Fatalf("groupShardBuilds: %v", err)
	}

	for name := range builds[order[0]].buildArgs() {
		// GO_IMAGE picks the builder's FROM image, so it is the one global build arg.
		if name == service.GoImageBuildArg {
			if !global[name] {
				t.Errorf("build arg %s has no ARG above the first FROM in world.Dockerfile", name)
			}

			continue
		}

		if !builder[name] {
			t.Errorf("build arg %s has no ARG in world.Dockerfile's builder stage", name)
		}
	}

	if !strings.Contains(string(worldDockerfile), `-ldflags "${`+service.LDFlagsBuildArg+`}"`) {
		t.Errorf("world.Dockerfile does not pass %s to go build -ldflags", service.LDFlagsBuildArg)
	}
}

// A path-kind [[services]] entry builds from project source, so the build pipeline must
// pick it up. Selecting by role instead silently skipped it and `world start` then tried
// to pull an image that only ever exists locally.
func TestIsWorldService_IncludesPathKindGameServices(t *testing.T) {
	t.Parallel()

	cfg := &service.Config{WorldToml: worldtoml.Config{Project: "demo"}}
	built := service.GameServiceFromConfig(cfg, worldtoml.GameService{ID: "meta", Path: "services/meta"})
	pulled := service.GameServiceFromConfig(cfg, worldtoml.GameService{ID: "db", Image: "postgres:16"})

	if !IsWorldService(built) {
		t.Fatalf("path-kind service must be built: %#v", built)
	}

	if IsWorldService(pulled) {
		t.Fatalf("image-kind service must not be built: %#v", pulled)
	}

	if names := WorldBuildImageNames(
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
			map[string]string{service.ProjectLabel: "demo", service.WorldImageNameLabel: "demo-game-shard"}, true,
		},
		"another project, labelled": {
			map[string]string{service.ProjectLabel: "other", service.WorldImageNameLabel: "other-game-shard"}, false,
		},
		"legacy image of this project": {
			map[string]string{service.WorldImageNameLabel: "demo-game-shard"}, true,
		},
		"legacy path-kind service of this project": {
			map[string]string{service.WorldImageNameLabel: "demo-meta-service"}, true,
		},
		"legacy image of another project": {
			map[string]string{service.WorldImageNameLabel: "other-game-shard"}, false,
		},
		"no labels at all": {map[string]string{}, false},
		// A labelled image wins on the label even when the name happens to collide.
		"another project whose image name we also build": {
			map[string]string{service.ProjectLabel: "other", service.WorldImageNameLabel: "demo-game-shard"}, false,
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

	gctx, cancel := context.WithCancelCause(t.Context())
	if got := itemErr(gctx, own); !errors.Is(got, own) {
		t.Fatalf("live group: want the item's own error, got %v", got)
	}

	cancel(errors.New("sibling failed"))

	if got := itemErr(gctx, own); !errors.Is(got, context.Canceled) {
		t.Fatalf("canceled group: want context.Canceled, got %v", got)
	}
}

// TestStopOptionsOutlastAShardsCleanShutdown: a stop sends SIGINT and waits longer than a shard's
// clean shutdown, two host bounds of 15 s, before Docker kills the container.
func TestStopOptionsOutlastAShardsCleanShutdown(t *testing.T) {
	t.Parallel()

	opts := stopOptions()
	if opts.Signal != "SIGINT" {
		t.Fatalf("stop signal %q, want SIGINT", opts.Signal)
	}

	if opts.Timeout == nil || *opts.Timeout <= 2*15 {
		t.Fatalf("stop timeout %v s: a shard needs more than 30 s, and none is Docker's 10 s", opts.Timeout)
	}
}

type failingStreamReader struct {
	chunks []string
	idx    int
	err    error
}

func (r *failingStreamReader) Read(p []byte) (int, error) {
	if r.idx < len(r.chunks) {
		n := copy(p, r.chunks[r.idx])
		r.idx++

		return n, nil
	}

	return 0, r.err
}

func (r *failingStreamReader) Close() error { return nil }

func TestDrainBuildResponseSurfacesMidStreamReadError(t *testing.T) {
	t.Parallel()

	boom := errors.New("connection reset by peer")
	body := &failingStreamReader{
		chunks: []string{`{"stream":"Step 1/2"}` + "\n"},
		err:    boom,
	}

	err := drainBuildResponse(t.Context(), body, "demo-game-shard")
	if !errors.Is(err, boom) {
		t.Fatalf("drainBuildResponse error = %v, want %v", err, boom)
	}
}

func TestProcessPullEventsSurfacesReadErrorAndResetsEvent(t *testing.T) {
	t.Parallel()

	c := &Client{logger: slog.New(slog.DiscardHandler)}

	t.Run("mid-stream read error", func(t *testing.T) {
		t.Parallel()

		boom := errors.New("unexpected EOF from daemon")
		body := &failingStreamReader{
			chunks: []string{`{"status":"Downloading","progressDetail":{"current":10,"total":100}}` + "\n"},
			err:    boom,
		}

		err := c.processPullEvents(t.Context(), body, "img:latest", nil)
		if !errors.Is(err, boom) {
			t.Fatalf("processPullEvents error = %v, want %v", err, boom)
		}
	})

	t.Run("omitted progressDetail does not reuse prior layer totals", func(t *testing.T) {
		t.Parallel()

		// Layer 1 has total=100, current=20 (20%). Layer 2 reports current=50 with no total
		// (omitted); stale event reuse would falsely compute 50/100 = 50%.
		stream := `{"status":"Downloading","progressDetail":{"current":20,"total":100}}` + "\n" +
			`{"status":"Downloading","progressDetail":{"current":50}}` + "\n" +
			`{"status":"Verifying Checksum"}` + "\n"

		var percents []int64

		err := c.processPullEvents(
			t.Context(),
			io.NopCloser(strings.NewReader(stream)),
			"img:latest",
			func(p int64) { percents = append(percents, p) },
		)
		if err != nil {
			t.Fatalf("processPullEvents error = %v", err)
		}

		if len(percents) != 1 || percents[0] != 20 {
			t.Fatalf("percents = %v, want [20]", percents)
		}
	})

	t.Run("errorDetail in stream aborts pull", func(t *testing.T) {
		t.Parallel()

		stream := `{"status":"Downloading","progressDetail":{"current":10,"total":100}}` + "\n" +
			`{"errorDetail":{"message":"unauthorized: access denied"}}` + "\n" +
			`{"status":"Downloading","progressDetail":{"current":90,"total":100}}` + "\n"

		var percents []int64

		err := c.processPullEvents(
			t.Context(),
			io.NopCloser(strings.NewReader(stream)),
			"img:latest",
			func(p int64) { percents = append(percents, p) },
		)
		if err == nil || !strings.Contains(err.Error(), "unauthorized: access denied") {
			t.Fatalf("processPullEvents error = %v, want errorDetail message", err)
		}

		if len(percents) != 1 || percents[0] != 10 {
			t.Fatalf("percents = %v, want pull to stop after errorDetail", percents)
		}
	})

	t.Run("plain error field in stream aborts pull", func(t *testing.T) {
		t.Parallel()

		stream := `{"status":"Pulling from library/foo"}` + "\n" +
			`{"error":"manifest unknown"}` + "\n"

		err := c.processPullEvents(t.Context(), io.NopCloser(strings.NewReader(stream)), "img:latest", nil)
		if err == nil || !strings.Contains(err.Error(), "manifest unknown") {
			t.Fatalf("processPullEvents error = %v, want manifest unknown", err)
		}
	})
}

// Not parallel: points DOCKER_HOST at a fake HTTP daemon to verify ImagesToPull
// propagates non-NotFound ImageInspect errors instead of swallowing them.
func TestImagesToPull_PropagatesInspectErrors(t *testing.T) {
	statusByImage := map[string]int{
		"cached:1": http.StatusOK,
		"absent:1": http.StatusNotFound,
		"broken:1": http.StatusInternalServerError,
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")

		if strings.HasSuffix(r.URL.Path, "/json") && strings.Contains(r.URL.Path, "/images/") {
			_, rest, _ := strings.Cut(r.URL.Path, "/images/")
			img := strings.TrimSuffix(rest, "/json")
			code := statusByImage[img]

			switch code {
			case http.StatusOK:
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(`{"Id":"sha256:abc"}`))
			case http.StatusNotFound:
				w.WriteHeader(http.StatusNotFound)
				_, _ = w.Write([]byte(`{"message":"No such image"}`))
			default:
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = w.Write([]byte(`{"message":"daemon storage broken"}`))
			}

			return
		}

		w.WriteHeader(http.StatusNotFound)
	}))
	t.Cleanup(srv.Close)

	t.Setenv("DOCKER_HOST", "tcp://"+strings.TrimPrefix(srv.URL, "http://"))
	t.Setenv("DOCKER_API_VERSION", "1.47")
	t.Setenv("DOCKER_TLS_VERIFY", "")
	t.Setenv("DOCKER_CERT_PATH", "")

	dc, err := NewClient(&service.Config{}, &ClientOptions{Logger: slog.New(slog.DiscardHandler)})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}

	t.Cleanup(func() { _ = dc.Close() })

	// Cached image is excluded; NotFound image is returned with no error.
	got, err := dc.ImagesToPull(t.Context(), []service.Service{
		{Name: "a", Image: "cached:1"},
		{Name: "b", Image: "absent:1"},
	})
	if err != nil {
		t.Fatalf("ImagesToPull(cached+absent): unexpected error: %v", err)
	}

	if len(got) != 1 || got[0] != "absent:1" {
		t.Fatalf("ImagesToPull(cached+absent) = %v, want [absent:1]", got)
	}

	// Non-NotFound inspect error must propagate instead of returning nil.
	_, err = dc.ImagesToPull(t.Context(), []service.Service{
		{Name: "c", Image: "broken:1"},
	})
	if err == nil || !strings.Contains(err.Error(), "inspect image broken:1") {
		t.Fatalf("ImagesToPull(broken) error = %v, want inspect image error", err)
	}
}
