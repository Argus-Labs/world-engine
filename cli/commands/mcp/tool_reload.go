package mcp

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
	"github.com/rotisserie/eris"

	"github.com/argus-labs/world-engine/cli/pkg/docker"
	"github.com/argus-labs/world-engine/cli/pkg/local"
	worldtoml "github.com/argus-labs/world-engine/cli/pkg/toml"
)

// reloadTimeout is a hang backstop, not a budget: a warm reload runs in seconds,
// so this only needs headroom for a cold Docker cache.
const reloadTimeout = 5 * time.Minute

// ReloadInput is the structured input for the reload tool.
type ReloadInput struct {
	WorldPath string `json:"world_path"         jsonschema_description:"Path to the world project directory containing world.toml (the source that gets rebuilt). Required — unlike the read-only tools, this one compiles local code."`
	ShardID   string `json:"shard_id,omitempty" jsonschema_description:"Shard to reload, e.g. 'game'. Defaults to every shard in world.toml. A pool reloads as a whole — its replicas cannot roll independently."`
	Purge     bool   `json:"purge,omitempty"    jsonschema_description:"Wipe the reloaded shards' state (each instance's journal; JetStream snapshots on the first Cardinal) so they restart from tick 0. Defaults to false, which keeps existing state and just rolls the new images in."`
}

// ReloadOutput is the structured output for the reload tool.
type ReloadOutput struct {
	Organization string   `json:"organization" jsonschema_description:"World organization from world.toml"`
	Project      string   `json:"project"      jsonschema_description:"World project from world.toml"`
	Shards       []string `json:"shards"       jsonschema_description:"Shard IDs that were rebuilt and reloaded"`
	Purged       bool     `json:"purged"       jsonschema_description:"Whether the reloaded shards' state was wiped"`
	Status       string   `json:"status"       jsonschema_description:"Human-readable result summary"`
}

// registerReloadTool registers the reload tool — the MCP counterpart of
// `world reload`, for rolling freshly compiled shard code into a running world.
func (s *mcpServer) registerReloadTool(srv *server.MCPServer) {
	reloadTool := mcp.NewTool(
		"reload",
		mcp.WithDescription(
			"Rebuild a running world's Cardinal shards from local source and recreate their containers. "+
				"Use this after editing shard code to (1) confirm the new code compiles — a build failure "+
				"aborts with the compiler error and leaves the world untouched — and (2) run against it. "+
				"By default every shard is reloaded and existing state is kept; set shard_id to reload one "+
				"shard, and purge to wipe the reloaded shards' state so they restart from tick 0. The build "+
				"runs first; only once it succeeds is any container touched. NATS and Postgres "+
				"stay up throughout, so the reload skips the cold start. A reload that changed any command, "+
				"component, or event makes earlier introspect results stale — run introspect again for the "+
				"updated schemas. A reload of pure system-logic changes leaves them valid. Requires a running "+
				"world and a local world.toml at world_path.",
		),
		mcp.WithInputSchema[ReloadInput](),
		mcp.WithOutputSchema[ReloadOutput](),
	)
	srv.AddTool(reloadTool, strictToolHandler(s.reloadHandler))
}

// reloadHandler validates preconditions (world running, layout valid, shard exists),
// builds the shards outside the project lock so reads stay responsive, then re-acquires
// the lock to purge/redeploy containers.
func (s *mcpServer) reloadHandler(
	ctx context.Context,
	_ mcp.CallToolRequest,
	args ReloadInput,
) (ReloadOutput, error) {
	worldPath := strings.TrimSpace(args.WorldPath)
	if worldPath == "" {
		return ReloadOutput{}, eris.New(
			"world_path is required (path to the world project directory containing world.toml)")
	}

	worldPath = filepath.Clean(worldPath)
	shardID := strings.TrimSpace(args.ShardID)

	ctx, cancel := ensureDeadline(ctx, reloadTimeout)
	defer cancel()

	// Fail fast before compiling when the world is stopped, the layout drifted,
	// or shard_id does not exist — then release the lock so reads stay unblocked
	// during the build.
	if err := s.preflightReload(ctx, worldPath, shardID); err != nil {
		return ReloadOutput{}, err
	}

	// Build before touching containers so a compile error leaves the running world untouched.
	cfg, shardIDs, err := buildWorldImages(ctx, worldPath, shardID, false)
	if err != nil {
		return ReloadOutput{}, eris.Wrap(err, "build failed (did the new shard code compile?)")
	}

	rt, release, err := s.worlds.open(worldPath)
	if err != nil {
		return ReloadOutput{}, eris.Wrap(err, "open world")
	}
	defer release()

	if err := rt.EnsureRunning(ctx); err != nil {
		return ReloadOutput{}, err
	}

	if err := reloadShards(ctx, rt, cfg, shardIDs, args.Purge); err != nil {
		return ReloadOutput{}, err
	}

	status := fmt.Sprintf("rebuilt and reloaded %d shard(s) for %s/%s",
		len(shardIDs), cfg.Organization, cfg.Project)
	if args.Purge {
		status += " on fresh state (tick reset to 0)"
	}

	return ReloadOutput{
		Organization: cfg.Organization,
		Project:      cfg.Project,
		Shards:       shardIDs,
		Purged:       args.Purge,
		Status:       status,
	}, nil
}

func (s *mcpServer) preflightReload(ctx context.Context, worldPath, shardID string) error {
	cfg, err := docker.NewClientConfig(worldPath, false)
	if err != nil {
		return eris.Wrap(err, "open world")
	}

	if shardID != "" && !slices.Contains(cfg.WorldToml.ShardIDs(), shardID) {
		return eris.Errorf("shard %q is not defined in world.toml", shardID)
	}

	rt, release, err := s.worlds.forPreflight(cfg)
	if err != nil {
		return eris.Wrap(err, "open world")
	}
	defer release()

	if err := rt.EnsureRunning(ctx); err != nil {
		return err
	}

	return rt.CheckLayout(ctx)
}

// reloadRuntime is the subset of *local.Runtime that reloadShards drives: the
// layout guard, per-shard purge, orphan pruning, deploy, and readiness wait.
// Defined as an interface so reloadShards is unit-testable without a Docker daemon.
type reloadRuntime interface {
	CheckLayout(ctx context.Context) error
	PurgeShard(ctx context.Context, shardID string, instanceIDs []string, onStep func(step string)) error
	PruneOrphanedShards(ctx context.Context) error
	Deploy(ctx context.Context, opts local.DeployOpts) error
	WaitForShardsReady(ctx context.Context, instanceIDs []string, onProgress func(ready, expected int)) (int, int)
}

// reloadShards recreates containers on already-built images. Without purge that
// is a plain redeploy onto existing state. With purge each targeted pool is
// undeployed and wiped first; after a purge error, orphan pruning and redeploy
// still run (stopping only if prune itself fails) so the world is not left
// missing shard containers, and the purge error is returned.
func reloadShards(
	ctx context.Context,
	rt reloadRuntime,
	cfg worldtoml.Config,
	shardIDs []string,
	purge bool,
) error {
	// A world started by `world start` is routed by that process; refuse what it would misroute.
	if err := rt.CheckLayout(ctx); err != nil {
		return err
	}

	var purgeErr error

	if purge {
		var errs []error

		for _, shardID := range shardIDs {
			instances := cfg.PoolInstances([]string{shardID})
			if err := rt.PurgeShard(ctx, shardID, instances, nil); err != nil {
				errs = append(errs, err)
			}
		}

		purgeErr = errors.Join(errs...)
	}

	// Reload only rolls its targets, so nothing else reconciles the instance set.
	if err := rt.PruneOrphanedShards(ctx); err != nil {
		return errors.Join(eris.Wrap(purgeErr, "purge shard state"), eris.Wrap(err, "failed to prune orphaned shards"))
	}

	if err := rt.Deploy(ctx, local.DeployOpts{ShardIDs: shardIDs}); err != nil {
		return errors.Join(eris.Wrap(purgeErr, "purge shard state"), eris.Wrap(err, "failed to deploy shards"))
	}

	if purgeErr != nil {
		return eris.Wrap(purgeErr, "purge shard state (shards were redeployed on un-wiped state)")
	}

	// Hold until the fresh containers accept connections; callers act the moment this
	// returns, so a shard that never comes back is an error rather than a silent pass.
	reloaded := cfg.PoolInstances(shardIDs)
	if ready, expected := rt.WaitForShardsReady(ctx, reloaded, nil); ready < expected {
		return eris.Errorf("only %d/%d shard instances came back up; check the shard logs", ready, expected)
	}

	return nil
}
