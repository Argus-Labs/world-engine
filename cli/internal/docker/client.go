package docker

import (
	"context"
	"log/slog"
	"strings"

	"github.com/moby/moby/client"
	"github.com/rotisserie/eris"

	"github.com/argus-labs/world-engine/cli/internal/docker/service"
	"github.com/argus-labs/world-engine/cli/internal/version"
)

// ClientOptions holds optional configuration for a Client.
// Pass nil to NewClient for default behaviour (silent logging).
type ClientOptions struct {
	Logger *slog.Logger
}

type Client struct {
	client *client.Client
	cfg    *service.Config
	logger *slog.Logger
}

// dockerImageClient is the subset of the moby docker client used to list and
// remove images during purge. Defined as an interface so the purge path can be
// unit-tested with a fake daemon instead of requiring a running one;
// *client.Client satisfies it.
type dockerImageClient interface {
	ImageList(ctx context.Context, options client.ImageListOptions) (client.ImageListResult, error)
	ImageRemove(
		ctx context.Context,
		imageID string,
		options client.ImageRemoveOptions,
	) (client.ImageRemoveResult, error)
}

// dockerContainerClient is the subset of the moby docker client used to inspect
// containers during readiness checks. Defined as an interface so the readiness
// path can be unit-tested with a fake daemon instead of requiring a running one;
// *client.Client satisfies it.
type dockerContainerClient interface {
	ContainerInspect(
		ctx context.Context,
		containerID string,
		options client.ContainerInspectOptions,
	) (client.ContainerInspectResult, error)
}

func NewClient(cfg *service.Config, opts *ClientOptions) (*Client, error) {
	cli, err := client.New(client.FromEnv)
	if err != nil {
		return nil, eris.Wrap(err, "Failed to create docker client")
	}

	logger := slog.New(slog.DiscardHandler)
	if opts != nil && opts.Logger != nil {
		logger = opts.Logger
	}

	return &Client{
		client: cli,
		cfg:    cfg,
		logger: logger,
	}, nil
}

func (c *Client) Close() error {
	return c.client.Close()
}

// SetConfig updates the client's project config (used when world.toml is reloaded in-place).
func (c *Client) SetConfig(cfg *service.Config) {
	c.cfg = cfg
}

// PruneWorldImages removes the Docker images world built for THIS project, as
// well as old NATS images used by world start. This is intended to be called
// after containers have been purged.
func (c *Client) PruneWorldImages(ctx context.Context) error {
	return pruneWorldImages(ctx, c.client, c.logger, c.cfg.WorldToml.Project, c.builtImageNames())
}

// pruneWorldImages implements PruneWorldImages against the injectable
// dockerImageClient seam so the purge path can be unit-tested without a real
// daemon. owned is the set of image names this project's world.toml builds (see
// ownsBuiltImage). It is best-effort: a single image failing to remove is logged
// and skipped rather than aborting the whole purge.
func pruneWorldImages(
	ctx context.Context,
	cli dockerImageClient,
	logger *slog.Logger,
	project string,
	owned map[string]struct{},
) error {
	// Every image world builds carries world-cli=world. Listing on that alone and
	// filtering in Go, rather than ANDing a second label filter, is deliberate: the
	// project label was added later, so an image an older CLI built carries only the
	// first one and a two-label filter would silently stop reclaiming it. Images built
	// before the framework was called World carry world-cli=cardinal instead, and are
	// not listed: they are removed once by hand (see the purge command's help).
	filters := make(client.Filters).
		Add("label", service.WorldImageLabel+"="+service.WorldImageValue)

	images, err := cli.ImageList(ctx, client.ImageListOptions{
		All:     true,
		Filters: filters,
	})
	if err != nil {
		return err
	}

	for _, img := range images.Items {
		if !ownsBuiltImage(img.Labels, project, owned) {
			continue
		}
		// Force: a rebuild keeps the tag, so the previous build is left untagged yet may
		// still be referenced, and the daemon then refuses an unforced delete and the image
		// leaks. The label cannot appear on an image world did not build, so forcing the
		// removal of one this project owns is safe and reclaims every tag in one call.
		_, removeErr := cli.ImageRemove(ctx, img.ID, client.ImageRemoveOptions{
			PruneChildren: true,
			Force:         true,
		})
		if removeErr != nil {
			// Best-effort cleanup: log and continue.
			logger.WarnContext(ctx, "failed to remove World image", "image", img.ID, "error", removeErr)
		}
	}

	// Then, best-effort remove old NATS image versions, keeping only the current
	// version in use by world-cli.
	currentImages := map[string]struct{}{
		service.DefaultNatsImage + version.Nats: {},
	}

	worldImagePrefixes := []string{
		service.DefaultNatsImage,
	}

	allImages, err := cli.ImageList(ctx, client.ImageListOptions{All: true})
	if err != nil {
		return err
	}

	for _, img := range allImages.Items {
		for _, tag := range img.RepoTags {
			// Skip non-world images quickly.
			if !hasWorldImagePrefix(tag, worldImagePrefixes) {
				continue
			}
			// Keep the current image versions.
			if _, keep := currentImages[tag]; keep {
				continue
			}

			_, removeErr := cli.ImageRemove(ctx, tag, client.ImageRemoveOptions{
				PruneChildren: true,
			})
			if removeErr != nil {
				logger.WarnContext(ctx, "failed to remove old world image", "tag", tag, "error", removeErr)
			}
		}
	}

	return nil
}

// hasWorldImagePrefix reports whether tag starts with any of the given prefixes.
func hasWorldImagePrefix(tag string, prefixes []string) bool {
	for _, prefix := range prefixes {
		if strings.HasPrefix(tag, prefix) {
			return true
		}
	}

	return false
}

// builtImageNames is the set of image names this project's world.toml would build.
func (c *Client) builtImageNames() map[string]struct{} {
	built := append(service.ShardBuildServices(c.cfg), service.SourceGameServices(c.cfg)...)
	names := WorldBuildImageNames(built)

	owned := make(map[string]struct{}, len(names))
	for _, n := range names {
		owned[n] = struct{}{}
	}

	return owned
}

// ownsBuiltImage reports whether an image world built belongs to this project.
// The project label is authoritative when present. Images from a CLI older than
// that label fall back to the image name, which has always been project-scoped
// ("<project>-<id>-shard" / "-service"), so purge still reclaims them without
// ever matching another project's. That covers images labeled world-cli=world only:
// the listing above never returns the world-cli=cardinal ones.
func ownsBuiltImage(labels map[string]string, project string, owned map[string]struct{}) bool {
	if p, ok := labels[service.ProjectLabel]; ok {
		return p == project
	}

	_, ok := owned[labels[service.WorldImageNameLabel]]

	return ok
}
