package docker

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"

	cerrdefs "github.com/containerd/errdefs"
	"github.com/goccy/go-json"
	"github.com/moby/moby/client"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"golang.org/x/sync/errgroup"

	"github.com/argus-labs/world-engine/cli/internal/docker/service"
)

type pullEvent struct {
	Status         string           `json:"status"`
	Error          string           `json:"error"`
	ErrorDetail    *pullErrorDetail `json:"errorDetail,omitempty"`
	ProgressDetail *pullProgress    `json:"progressDetail,omitempty"`
}

type pullErrorDetail struct {
	Message string `json:"message"`
}

type pullProgress struct {
	Current int64 `json:"current"`
	Total   int64 `json:"total"`
}

// PullImages pulls all required images for the given services concurrently.
// The optional progress callback is called as each image pull progresses.
// Passing nil means "no progress needed". The callback is serialized
// internally — callers do not need to synchronize.
//
// Progress fields used:
//   - Name:    the image reference being pulled (e.g. "docker.io/library/golang:1.25")
//   - State:   StatePulling while in progress, StatePulled on completion
//   - Current: download percentage (0–100), only meaningful when State == StatePulling
//   - Total:   always 100
//   - Err:     non-nil when the individual image pull fails (the function's
//     return value is the authoritative error; Err is for per-item UI updates)
func (c *Client) PullImages(ctx context.Context, services []service.Service, progress func(Progress)) error {
	progress = synchronized(progress)

	images := make(map[string]ocispec.Platform)
	if err := c.filterImages(ctx, images, services...); err != nil {
		return err
	}

	if len(images) == 0 {
		return nil
	}

	c.logger.InfoContext(ctx, "starting to pull images", "count", len(images))

	g, gctx := errgroup.WithContext(ctx)

	for imageName, platform := range images {
		g.Go(func() error {
			notify(progress, Progress{Name: imageName, State: StatePulling, Current: 0, Total: 100})

			err := c.pullSingleImage(gctx, imageName, platform, func(percent int64) {
				notify(progress, Progress{Name: imageName, State: StatePulling, Current: percent, Total: 100})
			})
			if err = c.cachedOrErr(gctx, imageName, err); err != nil {
				notify(progress, Progress{Name: imageName, State: StatePulling, Err: itemErr(gctx, err)})
				return fmt.Errorf("error pulling image %s: %w", imageName, err)
			}

			notify(progress, Progress{Name: imageName, State: StatePulled, Current: 100, Total: 100})

			return nil
		})
	}

	return g.Wait()
}

// cachedOrErr downgrades a failed pull to a warning when ref is in the local store:
// offline, or a local-only ":latest" that filterImages always re-checks.
func (c *Client) cachedOrErr(ctx context.Context, ref string, pullErr error) error {
	if pullErr == nil {
		return nil
	}

	if _, err := c.client.ImageInspect(ctx, ref); err != nil {
		return pullErr
	}

	c.logger.WarnContext(ctx, "pull failed, using cached image", "image", ref, "err", pullErr)

	return nil
}

// ImagesToPull is PullImages' dry run: returns the image names it would
// actually pull for services (cached/non-":latest" images excluded),
// without pulling. Empty means callers can skip opening progress UI.
func (c *Client) ImagesToPull(ctx context.Context, services []service.Service) []string {
	images := make(map[string]ocispec.Platform)
	if err := c.filterImages(ctx, images, services...); err != nil {
		c.logger.WarnContext(ctx, "failed to inspect local images", "error", err)
	}

	names := make([]string, 0, len(images))
	for name := range images {
		names = append(names, name)
	}

	return names
}

// filterImages collects the unique images that need to be pulled (skipping
// images that already exist locally unless tagged :latest, and skipping images
// built from project source while still traversing their dependencies).
func (c *Client) filterImages(
	ctx context.Context,
	images map[string]ocispec.Platform,
	services ...service.Service,
) error {
	for _, svc := range services {
		if err := c.collectServiceImages(ctx, images, svc); err != nil {
			return err
		}
	}

	return nil
}

func (c *Client) collectServiceImages(
	ctx context.Context,
	images map[string]ocispec.Platform,
	svc service.Service,
) error {
	if err := ctx.Err(); err != nil {
		return err
	}

	needsPull, err := c.needsImagePull(ctx, svc)
	if err != nil {
		return err
	}

	if needsPull {
		c.recordImageToPull(ctx, images, svc)
	}

	return c.filterImages(ctx, images, svc.Dependencies...)
}

func (c *Client) needsImagePull(ctx context.Context, svc service.Service) (bool, error) {
	alwaysPull := strings.HasSuffix(svc.Image, ":latest")

	_, err := c.client.ImageInspect(ctx, svc.Image)
	if err != nil && !cerrdefs.IsNotFound(err) {
		if ctx.Err() != nil {
			return false, ctx.Err()
		}

		return false, fmt.Errorf("inspect image %s: %w", svc.Image, err)
	}

	if err == nil && !alwaysPull {
		c.logger.DebugContext(ctx, "image already exists, skipping pull", "image", svc.Image)
		return false, nil
	}

	if alwaysPull {
		c.logger.DebugContext(ctx, "force pulling latest image", "image", svc.Image)
	}

	return true, nil
}

func (c *Client) recordImageToPull(
	ctx context.Context,
	images map[string]ocispec.Platform,
	svc service.Service,
) {
	if IsWorldService(svc) {
		c.logger.DebugContext(ctx, "image will be built, skipping pull", "image", svc.Image)
		return
	}

	if hasPlatform(svc.Platform) {
		images[svc.Image] = svc.Platform
		c.logger.DebugContext(ctx, "added image to pull list", "image", svc.Image, "platform", svc.Platform)

		return
	}

	images[svc.Image] = ocispec.Platform{}
	c.logger.DebugContext(ctx, "added image to pull list", "image", svc.Image)
}

// pullSingleImage pulls a single Docker image and reports progress via onPercent.
func (c *Client) pullSingleImage(
	ctx context.Context,
	imageName string,
	platform ocispec.Platform,
	onPercent func(int64),
) error {
	c.logger.InfoContext(ctx, "starting pull for image", "image", imageName)

	responseBody, err := c.client.ImagePull(ctx, imageName, pullOptions(platform))
	if err != nil {
		return fmt.Errorf("error pulling image %s: %w", imageName, err)
	}
	defer responseBody.Close()

	if err := c.processPullEvents(ctx, responseBody, imageName, onPercent); err != nil {
		return err
	}

	c.logger.InfoContext(ctx, "completed pull for image", "image", imageName)

	return nil
}

func pullOptions(platform ocispec.Platform) client.ImagePullOptions {
	opts := client.ImagePullOptions{}
	if hasPlatform(platform) {
		opts.Platforms = append(opts.Platforms, platform)
	}

	return opts
}

func hasPlatform(platform ocispec.Platform) bool {
	return platform.OS != "" || platform.Architecture != "" || platform.Variant != ""
}

// processPullEvents processes Docker pull events and reports progress via onPercent.
func (c *Client) processPullEvents(
	ctx context.Context,
	responseBody io.ReadCloser,
	imageName string,
	onPercent func(int64),
) error {
	decoder := json.NewDecoder(responseBody)

	var current int64

	for {
		if err := ctx.Err(); err != nil {
			c.logger.InfoContext(ctx, "image pull canceled", "image", imageName)
			return err
		}

		var event pullEvent
		if err := decoder.Decode(&event); err != nil {
			if errors.Is(err, io.EOF) {
				return ctx.Err()
			}

			if ctx.Err() != nil {
				c.logger.InfoContext(ctx, "image pull canceled", "image", imageName)
				return ctx.Err()
			}

			return fmt.Errorf("error decoding event for %s: %w", imageName, err)
		}

		if err := checkPullEventError(event, imageName); err != nil {
			return err
		}

		if percent, ok := extractPullPercent(event); ok && percent > current {
			current = percent
			if onPercent != nil {
				onPercent(current)
			}

			c.logger.DebugContext(ctx, "pull progress", "image", imageName, "percent", current)
		}
	}
}

// checkPullEventError checks for error fields in a Docker pull event.
func checkPullEventError(event pullEvent, imageName string) error {
	if event.ErrorDetail != nil && event.ErrorDetail.Message != "" {
		return fmt.Errorf("pull error for image %s: %s", imageName, event.ErrorDetail.Message)
	}

	if event.Error != "" {
		return fmt.Errorf("pull error for image %s: %s", imageName, event.Error)
	}

	return nil
}

// extractPullPercent extracts the completion percentage from a Docker pull event.
func extractPullPercent(event pullEvent) (int64, bool) {
	if event.ProgressDetail == nil || event.ProgressDetail.Total <= 0 {
		return 0, false
	}

	percent := event.ProgressDetail.Current * 100 / event.ProgressDetail.Total

	return percent, true
}
