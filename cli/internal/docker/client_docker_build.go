package docker

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	_ "embed"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/goccy/go-json"
	"github.com/moby/go-archive"
	"github.com/moby/moby/api/types/build"
	"github.com/moby/moby/client"
	"github.com/moby/patternmatcher/ignorefile"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"golang.org/x/mod/modfile"
	"golang.org/x/sync/errgroup"

	"github.com/argus-labs/world-engine/cli/internal/docker/service"
)

//go:embed world.Dockerfile
var worldDockerfile []byte

// worldDockerfileName is the in-tar path under which the embedded Dockerfile
// is injected into every World build context. The leading underscore avoids
// collisions with anything a user might check in.
const worldDockerfileName = "__world.Dockerfile"

// defaultBuildIgnores returns paths always excluded from the build context, regardless
// of the project's .dockerignore. Keeps the context small when a consumer
// has no .dockerignore at the project root.
func defaultBuildIgnores() []string {
	return []string{
		".git",
		".git/**",
		"snapshots",
		"snapshots/**",
		"node_modules",
		"**/node_modules",
		"dist",
		"**/dist",
		"**/*.exe",
	}
}

// WorldBuildImageNames returns the unique World image tags that would be
// built for services, preserving first-seen service order.
func WorldBuildImageNames(services []service.Service) []string {
	names := make([]string, 0, len(services))

	seen := make(map[string]struct{}, len(services))
	for _, svc := range services {
		if !IsWorldService(svc) {
			continue
		}

		if _, ok := seen[svc.Image]; ok {
			continue
		}

		seen[svc.Image] = struct{}{}
		names = append(names, svc.Image)
	}

	return names
}

// shardBuild is one image build plus every container that runs from it. Pool
// members share a shardBuild so the image is built once and reused.
type shardBuild struct {
	image       string
	serviceName string            // representative service, used for build labels
	args        map[string]string // its BuildArgs, with SHARD_PATH normalized
	target      string
	containers  []string // all container names that use this image
}

// buildArgs is the build's args with GO_IMAGE added.
func (sb *shardBuild) buildArgs() map[string]*string {
	out := make(map[string]*string, len(sb.args)+1)
	for k, v := range sb.args {
		out[k] = &v
	}

	// Forward GO_IMAGE from the GoBuilderImage constant so source builds use the
	// Go version the dependency pre-pull fetched, not world.Dockerfile's older
	// ARG default — the constant is the single source of truth.
	goImage := service.GoBuilderImage
	out[service.GoImageBuildArg] = &goImage

	return out
}

// groupShardBuilds groups the World services by image tag so pooled replicas
// ("game", "game-2", ...) build once, and returns the builds in first-seen order.
func groupShardBuilds(services []service.Service) (map[string]*shardBuild, []string, error) {
	builds := make(map[string]*shardBuild)

	var order []string

	for _, s := range services {
		if !IsWorldService(s) {
			continue
		}

		shardPath, ok := s.BuildArgs[service.ShardPathBuildArg]
		if !ok || strings.TrimSpace(shardPath) == "" {
			return nil, nil, fmt.Errorf(
				"world service %s is missing %s build arg",
				s.Name,
				service.ShardPathBuildArg,
			)
		}

		b, exists := builds[s.Image]
		if !exists {
			args := maps.Clone(s.BuildArgs)
			args[service.ShardPathBuildArg] = strings.TrimPrefix(shardPath, "./")
			b = &shardBuild{
				image:       s.Image,
				serviceName: s.Name,
				args:        args,
				target:      s.BuildTarget,
			}
			builds[s.Image] = b
			order = append(order, s.Image)
		}

		b.containers = append(b.containers, s.Name)
	}

	return builds, order, nil
}

// BuildWorldImages builds Docker images for all World shard services
// using the dockerd-embedded BuildKit. Non-World services in the slice are
// silently skipped. The optional progress callback is called as each image
// build progresses. Passing nil means "no progress needed". The callback is
// serialized internally — callers do not need to synchronize.
//
// Progress fields used:
//   - Name:  the image reference being built (e.g. "my-shard:latest")
//   - State: StateBuilding while in progress, StateBuilt on completion
//   - Err:   non-nil when the individual image build fails (the function's
//     return value is the authoritative error; Err is for per-item UI updates)
func (c *Client) BuildWorldImages(
	ctx context.Context,
	services []service.Service,
	progress func(Progress),
) error {
	progress = synchronized(progress)

	if c.cfg == nil {
		return errors.New("docker client missing config; cannot determine project root")
	}

	builds, order, err := groupShardBuilds(services)
	if err != nil {
		return err
	}

	if len(builds) == 0 {
		return nil
	}

	platform := ocispec.Platform{OS: "linux", Architecture: runtime.GOARCH}
	c.logger.InfoContext(ctx, "building World shard images with docker",
		"count", len(builds), "platform", platform)

	userIgnores, err := c.readDockerignore(ctx, c.cfg.RootDir)
	if err != nil {
		return fmt.Errorf("failed to read .dockerignore: %w", err)
	}

	ignorePatterns := slices.Concat(defaultBuildIgnores(), userIgnores)

	// Every image builds from the project root with the same Dockerfile; SHARD_PATH picks
	// the shard. Build the context once and share it.
	buildContext, err := bufferedBuildContext(
		ctx,
		c.cfg.RootDir,
		ignorePatterns,
		worldDockerfile,
		worldDockerfileName,
	)
	if err != nil {
		err = fmt.Errorf("failed to build context tarball: %w", err)
		// Every image shares this context, so every image row failed.
		for _, image := range order {
			notify(progress, Progress{Name: image, State: StateBuilding, Err: itemErr(ctx, err)})
		}

		return err
	}

	g, gctx := errgroup.WithContext(ctx)

	for _, image := range order {
		build := builds[image]

		g.Go(func() error {
			notify(progress, Progress{Name: build.image, State: StateBuilding})

			err := c.buildSingleWorldWithDocker(gctx, build, platform, buildContext)
			if err != nil {
				notify(progress, Progress{Name: build.image, State: StateBuilding, Err: itemErr(gctx, err)})
				return err
			}

			notify(progress, Progress{Name: build.image, State: StateBuilt})

			return nil
		})
	}

	return g.Wait()
}

func (c *Client) buildSingleWorldWithDocker(
	ctx context.Context,
	sb *shardBuild,
	platform ocispec.Platform,
	buildContext []byte,
) error {
	// Containers on this image are deliberately left alone: the deploy that follows a
	// successful build recreates them (local.Runtime.recreate), and removing them here
	// would take the running world down when the build fails — which is exactly when
	// `world reload` promises to leave it untouched.
	c.logger.InfoContext(ctx, "building World shard with docker",
		"image", sb.image, "containers", sb.containers, "import", sb.args[service.ShardPathBuildArg])

	target := sb.target
	if target == "" {
		target = "runtime"
	}

	opts := client.ImageBuildOptions{
		Tags:        []string{sb.image},
		Dockerfile:  worldDockerfileName,
		Target:      target,
		Platforms:   []ocispec.Platform{platform},
		Remove:      true,
		ForceRemove: true,
		Version:     build.BuilderBuildKit,
		BuildArgs:   sb.buildArgs(),
		Labels: map[string]string{
			service.WorldImageLabel: service.WorldImageValue,
			// Scopes `purge --image` to this world; without it the prune filter matches
			// every project's images on the machine.
			service.ProjectLabel:          c.cfg.WorldToml.Project,
			service.WorldServiceNameLabel: sb.serviceName,
			service.WorldImageNameLabel:   sb.image,
		},
	}

	resp, err := c.client.ImageBuild(ctx, bytes.NewReader(buildContext), opts)
	if err != nil {
		return fmt.Errorf("failed to start docker build for %s: %w", sb.image, err)
	}
	defer closeAndLog(ctx, c.logger, "build response body", resp.Body)

	if err := drainBuildResponse(ctx, resp.Body, sb.image); err != nil {
		return fmt.Errorf("failed to build World shard image %s: %w", sb.image, err)
	}

	// Authoritative success check: the daemon must actually have a tag at the
	// expected name. This guards against silent successes if BuildKit ever
	// returns a clean event stream without producing the image.
	if _, err := c.client.ImageInspect(ctx, sb.image); err != nil {
		return fmt.Errorf("build for %s returned success but image is not present: %w", sb.image, err)
	}

	c.logger.InfoContext(ctx, "built and tagged shard image", "tag", sb.image)

	return nil
}

// readDockerignore reads patterns from <rootDir>/.dockerignore, returning nil
// if the file is absent.
func (c *Client) readDockerignore(ctx context.Context, rootDir string) ([]string, error) {
	f, err := os.Open(filepath.Join(rootDir, ".dockerignore"))
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}

		return nil, err
	}
	defer closeAndLog(ctx, c.logger, ".dockerignore", f)

	return ignorefile.ReadAll(f)
}

// bufferedBuildContext returns the build context gzipped in memory. Sent as a [bytes.Reader],
// a known-length body makes the Docker client send Content-Length rather than a chunked
// upload, which some daemons (Namespace CI runners) reject with "invalid tar header".
// dockerd detects gzip. BestSpeed: the body only crosses a local socket or a CI hop.
func bufferedBuildContext(
	ctx context.Context,
	rootDir string,
	ignorePatterns []string,
	dfContent []byte,
	dfName string,
) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	src, err := archive.TarWithOptions(rootDir, &archive.TarOptions{ExcludePatterns: ignorePatterns})
	if err != nil {
		return nil, err
	}
	defer src.Close()

	var buf bytes.Buffer

	gz, err := gzip.NewWriterLevel(&buf, gzip.BestSpeed)
	if err != nil {
		return nil, err
	}

	tw := tar.NewWriter(contextWriter{ctx, gz})
	if err := writeBuildContextTar(tw, src, dfContent, dfName); err != nil {
		return nil, err
	}

	if err := addLocalDependencies(ctx, tw, rootDir); err != nil {
		return nil, err
	}

	if err := tw.Close(); err != nil {
		return nil, err
	}

	if err := gz.Close(); err != nil {
		return nil, err
	}

	return buf.Bytes(), nil
}

// Ctrl+C interrupts both project files and any generated dependencies.
type contextWriter struct {
	ctx context.Context //nolint:containedctx // Scoped to one build.
	w   io.Writer
}

func (w contextWriter) Write(p []byte) (int, error) {
	if err := w.ctx.Err(); err != nil {
		return 0, err
	}

	return w.w.Write(p)
}

// When a local replacement points outside the context, Docker cannot follow
// it. Add a fresh dependency snapshot to this build only. Writing it into the
// project would also pin the developer's CLI to a stale copy. An explicit
// vendor directory remains authoritative.
func addLocalDependencies(ctx context.Context, tw *tar.Writer, root string) error {
	if _, err := os.Lstat(filepath.Join(root, "vendor")); !errors.Is(err, fs.ErrNotExist) {
		return err
	}

	path := filepath.Join(root, "go.mod")

	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}

	if err != nil {
		return fmt.Errorf("read project go.mod: %w", err)
	}

	mod, err := modfile.Parse(path, data, nil)
	if err != nil {
		return fmt.Errorf("parse project go.mod: %w", err)
	}

	if !slices.ContainsFunc(mod.Replace, func(r *modfile.Replace) bool {
		return r.New.Version == "" && !filepath.IsLocal(r.New.Path)
	}) {
		return nil
	}

	stage, err := os.MkdirTemp("", "world-build-*")
	if err != nil {
		return fmt.Errorf("create temporary build directory: %w", err)
	}
	defer os.RemoveAll(stage)

	// #nosec G204 -- the only variable argument is a new temporary directory owned by this build.
	cmd := exec.CommandContext(ctx, "go", "mod", "vendor", "-o", filepath.Join(stage, "vendor"))
	cmd.Dir = root

	cmd.Env = append(cmd.Environ(), "GOWORK=off")
	if out, err := cmd.CombinedOutput(); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}

		return fmt.Errorf("go mod vendor for Docker: %s: %w", strings.TrimSpace(string(out)), err)
	}

	return tw.AddFS(os.DirFS(stage))
}

// writeBuildContextTar writes the embedded Dockerfile entry first, then copies
// every entry from src into tw, dropping any source entry named dfName.
func writeBuildContextTar(tw *tar.Writer, src io.Reader, dfContent []byte, dfName string) error {
	// Fixed epoch ModTime keeps the tar bit-stable across builds — the embedded
	// Dockerfile content never changes within a release, so its mtime shouldn't
	// either. Avoids a latent reproducibility hazard if BuildKit ever begins
	// hashing mtimes for cache keys.
	if err := tw.WriteHeader(&tar.Header{
		Name:    dfName,
		Size:    int64(len(dfContent)),
		Mode:    0o644,
		ModTime: time.Unix(0, 0).UTC(),
	}); err != nil {
		return err
	}

	if _, err := tw.Write(dfContent); err != nil {
		return err
	}

	tr := tar.NewReader(src)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return nil
		}

		if err != nil {
			return err
		}

		if hdr.Name == dfName {
			continue
		}

		if err := tw.WriteHeader(hdr); err != nil {
			return err
		}

		if _, err := io.CopyN(tw, tr, hdr.Size); err != nil {
			return err
		}
	}
}

// buildEvent captures the error fields from /build's JSON event stream
// (covering both the legacy builder and BuildKit shapes), plus BuildKit's
// trace, whose step output a build error quotes. Other progress is ignored —
// it's reported via the Progress callback.
type buildEvent struct {
	ID          string            `json:"id,omitempty"`
	Aux         json.RawMessage   `json:"aux,omitempty"`
	ErrorDetail *buildErrorDetail `json:"errorDetail,omitempty"`
	Error       string            `json:"error,omitempty"`
}

type buildErrorDetail struct {
	Message string `json:"message"`
}

func drainBuildResponse(ctx context.Context, body io.Reader, imageName string) error {
	var output buildOutput

	decoder := json.NewDecoder(body)

	for {
		if err := ctx.Err(); err != nil {
			return err
		}

		var event buildEvent
		if err := decoder.Decode(&event); err != nil {
			if errors.Is(err, io.EOF) || ctx.Err() != nil {
				return ctx.Err()
			}

			return fmt.Errorf("decode build event for %s: %w", imageName, err)
		}

		if err := applyBuildEvent(&output, event, imageName); err != nil {
			return err
		}
	}
}

func applyBuildEvent(output *buildOutput, event buildEvent, imageName string) error {
	if event.ID == buildKitTraceID {
		var payload []byte
		if json.Unmarshal(event.Aux, &payload) == nil {
			output.add(payload)
		}

		return nil
	}

	if event.ErrorDetail != nil && event.ErrorDetail.Message != "" {
		return fmt.Errorf("build error for %s: %s%s", imageName, event.ErrorDetail.Message, output.tail())
	}

	if event.Error != "" {
		return fmt.Errorf("build error for %s: %s%s", imageName, event.Error, output.tail())
	}

	return nil
}

/////////////////////////////////////////////////////////////////////////////
/// Helper functions
/////////////////////////////////////////////////////////////////////////////

// closeAndLog runs c.Close and logs at warn level if it fails. Use as
// `defer closeAndLog(ctx, logger, "label", closer)` for io.Closers whose Close
// errors are non-fatal but worth surfacing for diagnostics.
func closeAndLog(ctx context.Context, logger *slog.Logger, label string, c io.Closer) {
	if err := c.Close(); err != nil {
		logger.WarnContext(ctx, "failed to close "+label, "error", err)
	}
}

// IsWorldService reports whether the service's image is built from project source.
// Shards always are; so are path-kind [[services]]. Keying off the build rather than the
// role is what keeps a service's image building — a role check silently skipped them.
func IsWorldService(s service.Service) bool {
	return s.BuildTarget != ""
}
