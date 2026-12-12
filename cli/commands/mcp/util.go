package mcp

import (
	"context"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"net/url"
	"os"
	"reflect"
	"slices"
	"strings"
	"time"

	"connectrpc.com/connect"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/rotisserie/eris"

	"github.com/argus-labs/world-engine/cli/pkg/docker"
	"github.com/argus-labs/world-engine/cli/pkg/docker/service"
	"github.com/argus-labs/world-engine/cli/pkg/local"
	worldtoml "github.com/argus-labs/world-engine/cli/pkg/toml"

	"github.com/argus-labs/world-engine/pkg/micro"
	"github.com/argus-labs/world-engine/proto/gen/go/worldengine/cardinal/v1/cardinalv1connect"
	microv1 "github.com/argus-labs/world-engine/proto/gen/go/worldengine/micro/v1"
)

// -------------------------------------------------------------------------------------------------
// Cardinal shard client utilities (shared by every tool that dials a shard RPC)
// -------------------------------------------------------------------------------------------------

const (
	// defaultDevPlayerID is the default player ID used for dev auth.
	defaultDevPlayerID = "mcp-dev-player"
	// defaultCommandTimeout is the default timeout for Cardinal RPC requests.
	defaultCommandTimeout = 30 * time.Second
)

// devAuthInterceptor implements connect.Interceptor to authenticate CardinalService
// requests. Cardinal's dev auth middleware (AuthModeDev) identifies the caller by an
// X-Player-Id header; an ARGUS world wants a bearer token instead.
type devAuthInterceptor struct {
	playerID string
	// target is the URL the request goes to. The Argus token is only ever attached to a
	// local one; see setAuthHeader.
	target string
}

// WrapUnary injects the credential on unary RPCs (SendCommand) — the only
// interceptor path the MCP tools use.
func (i *devAuthInterceptor) WrapUnary(next connect.UnaryFunc) connect.UnaryFunc {
	return func(ctx context.Context, req connect.AnyRequest) (connect.AnyResponse, error) {
		i.setAuthHeader(req.Header())
		return next(ctx, req)
	}
}

// devPlayerIDHeader is the header cardinal's dev auth reads as the player identity.
const devPlayerIDHeader = "X-Player-Id"

// argusTokenEnv carries an Argus JWT for worlds whose world.toml sets auth.mode
// to ARGUS: those shards reject the dev header, so an agent needs a real token to
// send commands. Unset (the default DEV world) keeps the dev header.
// #nosec G101 -- the name of an env var, not a credential
const argusTokenEnv = "WORLD_ARGUS_TOKEN"

// setAuthHeader writes the credential a shard will accept: a bearer token when one is
// configured AND the shard is on this machine, the dev player ID otherwise.
//
// The token is a real Argus credential and shard_url is caller-supplied, so attaching it
// to any host the caller names would hand the user's token to that host. Local worlds are
// the only thing this tool is for, so a non-local target never gets it; isLocalShardURL
// gates that, and the handler refuses the call outright so the drop is never silent.
func (i *devAuthInterceptor) setAuthHeader(h http.Header) {
	if token := strings.TrimSpace(os.Getenv(argusTokenEnv)); token != "" && isLocalShardURL(i.target) {
		h.Set("Authorization", "Bearer "+token)
		return
	}

	h.Set(devPlayerIDHeader, i.playerID)
}

// isLocalShardURL reports whether raw addresses a shard on this machine.
func isLocalShardURL(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil {
		return false
	}

	host := u.Hostname()
	if ip := net.ParseIP(host); ip != nil {
		return ip.IsLoopback()
	}

	return strings.EqualFold(host, "localhost")
}

// WrapStreamingClient injects the credential on streaming clients. Required
// by connect.Interceptor; the MCP tools make no streaming calls.
func (i *devAuthInterceptor) WrapStreamingClient(next connect.StreamingClientFunc) connect.StreamingClientFunc {
	return func(ctx context.Context, spec connect.Spec) connect.StreamingClientConn {
		conn := next(ctx, spec)
		i.setAuthHeader(conn.RequestHeader())

		return conn
	}
}

// WrapStreamingHandler is a pass-through required by connect.Interceptor; unused
// (the MCP tools are a client, not a server).
func (i *devAuthInterceptor) WrapStreamingHandler(next connect.StreamingHandlerFunc) connect.StreamingHandlerFunc {
	return func(ctx context.Context, conn connect.StreamingHandlerConn) error {
		return next(ctx, conn)
	}
}

// shardTarget is the resolved addressing for one shard RPC: the instance the
// call routes to, the base URL to reach it, and the ServiceAddress the shard
// validates the request against.
type shardTarget struct {
	instanceName string
	shardURL     string
	address      *microv1.ServiceAddress
}

// resolveShardTarget resolves how to reach a shard instance and the
// project.serviceId address Cardinal validates the request against (serviceId
// is always the instance name, never the pool id). A pinned shardURL skips
// instance lookup but not project resolution; pair it with the matching
// instance_name or the shard rejects the address.
func (w *worlds) resolveShardTarget(
	ctx context.Context,
	shardID, instanceName, shardURL, project string,
) (shardTarget, error) {
	instanceName = strings.TrimSpace(instanceName)

	if shardURL != "" {
		// Explicit URL: trust the caller's instance_name (or the first instance);
		// don't round-trip Docker to canonicalize it.
		if instanceName == "" {
			instanceName = shardID
		}
	} else {
		resolved, err := w.resolveInstanceName(ctx, project, shardID, instanceName)
		if err != nil {
			return shardTarget{}, err
		}

		instanceName = resolved
		shardURL = local.ShardAPIURL(project, instanceName)
	}

	return shardTarget{
		instanceName: instanceName,
		shardURL:     shardURL,
		address:      micro.GetAddress(project, instanceName),
	}, nil
}

// -------------------------------------------------------------------------------------------------
// General utilities
// -------------------------------------------------------------------------------------------------

// ensureDeadline returns a context with a default timeout if no deadline is already set.
// The caller must defer the returned cancel function.
func ensureDeadline(ctx context.Context, fallback time.Duration) (context.Context, context.CancelFunc) {
	if _, hasDeadline := ctx.Deadline(); hasDeadline {
		return ctx, func() {}
	}

	return context.WithTimeout(ctx, fallback)
}

// -------------------------------------------------------------------------------------------------
// DebugService utilities (shared by the introspect, get_state, and debug_control tools)
// -------------------------------------------------------------------------------------------------

// debugTargetArgs is the addressing subset shared by every tool that dials a
// shard's DebugService. It mirrors the identically-named fields on those tools'
// input structs, which stay flat so their generated JSON schemas keep one level.
type debugTargetArgs struct {
	shardID      string
	instanceName string
	project      string
	shardURL     string
	// managementURL is a v2 shard's management listener, which serves its debug service.
	managementURL string
}

// newDebugServiceClient builds a DebugService client for an already-resolved
// shard URL. DebugService is unauthenticated in dev, so no dev-auth sign-in.
func newDebugServiceClient(shardURL string) cardinalv1connect.DebugServiceClient {
	return cardinalv1connect.NewDebugServiceClient(
		&http.Client{Timeout: defaultCommandTimeout},
		shardURL,
	)
}

// dialShardDebugService validates the shard id, resolves the shard's project from
// the containers and then the target pool instance's edge URL, and returns a
// DebugService client aimed at it plus the resolved target.
func (w *worlds) dialShardDebugService(
	ctx context.Context,
	args debugTargetArgs,
) (cardinalv1connect.DebugServiceClient, shardTarget, error) {
	shardID, err := requireShardID(args.shardID)
	if err != nil {
		return nil, shardTarget{}, err
	}

	project, err := w.resolveShardWorld(ctx, shardID, args.project)
	if err != nil {
		return nil, shardTarget{}, err
	}

	target, err := w.resolveShardTarget(
		ctx, shardID, args.instanceName, args.shardURL, project,
	)
	if err != nil {
		return nil, shardTarget{}, err
	}

	return newDebugServiceClient(target.shardURL), target, nil
}

// -------------------------------------------------------------------------------------------------
// Tool handler wrapper
// -------------------------------------------------------------------------------------------------

// strictToolHandler wraps a structured handler so an argument the tool doesn't
// declare is rejected rather than dropped. encoding/json ignores unknown fields,
// which silently turns a misspelled parameter (e.g. "tail" for "tail_lines")
// into a fallback to the default — the caller gets a plausible answer to a
// question it didn't ask.
func strictToolHandler[TArgs any, TResult any](
	handler mcp.StructuredToolHandlerFunc[TArgs, TResult],
) func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	known := declaredArgNames[TArgs]()
	inner := mcp.NewStructuredToolHandler(handler)

	return func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		for name := range req.GetArguments() {
			if _, ok := known[name]; !ok {
				// A tool-error result, not a transport error: the caller can read
				// it and retry with a corrected name, same as any other tool failure.
				return mcp.NewToolResultErrorf(
					"unknown parameter %q; this tool accepts: %s",
					name, strings.Join(slices.Sorted(maps.Keys(known)), ", "),
				), nil
			}
		}

		return inner(ctx, req)
	}
}

// declaredArgNames returns the JSON names of an argument struct's exported
// fields — the same names the tool publishes in its input schema.
func declaredArgNames[T any]() map[string]struct{} {
	names := make(map[string]struct{})

	t := reflect.TypeFor[T]()
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}

	if t.Kind() != reflect.Struct {
		return names
	}

	for field := range t.Fields() {
		if !field.IsExported() {
			continue
		}

		name, _, _ := strings.Cut(field.Tag.Get("json"), ",")
		if name == "" {
			name = field.Name
		}

		if name != "-" {
			names[name] = struct{}{}
		}
	}

	return names
}

// -------------------------------------------------------------------------------------------------
// World build lifecycle helper (shared by reload and world_lifecycle)
// -------------------------------------------------------------------------------------------------

// buildWorldImages pulls dependencies and builds the world's Cardinal shard images
// via Docker. An empty shardID builds every shard. withServices also builds
// path-kind [[services]] and pre-pulls platform images (for start, not reload).
// Touches no containers, so it runs outside the per-project lock.
func buildWorldImages(
	ctx context.Context,
	worldPath, shardID string,
	withServices bool,
) (worldtoml.Config, []string, error) {
	var (
		cfg      worldtoml.Config
		shardIDs []string
	)

	err := docker.WithClient(worldPath, false, &docker.ClientOptions{Logger: slog.Default()},
		func(sc *service.Config, dockerClient *docker.Client) error {
			var filter []string

			if shardID != "" {
				filter = []string{shardID}
			}

			buildServices := service.ShardBuildServices(sc, filter...)
			if shardID != "" && len(buildServices) == 0 {
				return eris.Errorf("shard %q is not defined in world.toml", shardID)
			}

			// Only for callers that deploy services afterwards: reload never calls
			// DeployServices, so building a service there would leave the running
			// container on the old image.
			if withServices {
				buildServices = append(buildServices, service.SourceGameServices(sc)...)
			}

			// Pull build dependencies (golang + runtime base) before building, or
			// a cold cache fails with BuildKit "no active sessions". A start also
			// pulls platform images because ContainerCreate never pulls.
			pullServices := buildServices
			if withServices {
				pullServices = append(slices.Clone(buildServices), service.PlatformServices(sc)...)
			}

			if err := dockerClient.PullImages(ctx, pullServices, nil); err != nil {
				return eris.Wrap(err, "failed to pull images")
			}

			if err := dockerClient.BuildCardinalImages(ctx, buildServices, nil); err != nil {
				return eris.Wrap(err, "failed to build Cardinal images")
			}

			cfg = sc.WorldToml

			if shardID != "" {
				shardIDs = []string{shardID}
			} else {
				shardIDs = sc.WorldToml.ShardIDs()
			}

			return nil
		},
	)
	if err != nil {
		return worldtoml.Config{}, nil, err
	}

	return cfg, shardIDs, nil
}

// requireShardID trims a shard id and rejects an empty one with the uniform error
// every shard-scoped tool shares.
func requireShardID(raw string) (string, error) {
	shardID := strings.TrimSpace(raw)
	if shardID == "" {
		return "", eris.New("shard_id is required")
	}

	return shardID, nil
}
