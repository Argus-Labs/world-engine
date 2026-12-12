package mcp

import (
	"context"
	"fmt"
	"strings"

	"connectrpc.com/connect"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
	"github.com/rotisserie/eris"

	cardinalv1 "github.com/argus-labs/world-engine/proto/gen/go/worldengine/cardinal/v1"
	"github.com/argus-labs/world-engine/proto/gen/go/worldengine/cardinal/v1/cardinalv1connect"

	"github.com/argus-labs/world-engine/cli/internal/debug"
)

// Debug operations supported by the debug_control tool.
const (
	debugOpPause  = "pause"
	debugOpResume = "resume"
	debugOpStep   = "step"
	debugOpReset  = "reset"
)

// DebugControlInput is the structured input for the debug_control tool.
type DebugControlInput struct {
	ShardID       string `json:"shard_id"                 jsonschema_description:"ID of the shard to control"`
	Operation     string `json:"operation"                jsonschema_description:"Debug op: 'pause' halts ticking; 'resume' continues after a pause; 'step' advances exactly one tick (requires paused); 'reset' restores the world to its pre-tick-0 state (requires paused)."                                                                                                                                                                                                                                                                                                                                                    jsonschema:"enum=pause,enum=resume,enum=step,enum=reset"`
	InstanceName  string `json:"instance_name,omitempty"  jsonschema_description:"Specific pool instance; accepts variants like 'game-5', 'game 5', 'game5', or '5'. Defaults to the shard's first instance."`
	Project       string `json:"project,omitempty"        jsonschema_description:"Project (defaults to the world.toml in the working directory)"`
	Ticks         int    `json:"ticks,omitempty"          jsonschema_description:"For 'step': how many ticks to advance (default 1)."`
	ShardURL      string `json:"shard_url,omitempty"      jsonschema_description:"Cardinal shard API URL; auto-resolved (per instance) from the running containers when omitted. Set it for a shard of the first Cardinal that runs outside the world started by world_lifecycle (e.g. http://localhost:5000). A shard on the new runtime is driven at management_url instead."`
	ManagementURL string `json:"management_url,omitempty" jsonschema_description:"For a shard on the new runtime: its management listener, which serves its debug service and is not the address players reach: http:// and the management_address the shard logs (http://127.0.0.1:5001 by default). Not needed for a shard of the running world: without it such a shard is reached at the management listener its container publishes, with the token the container keeps. The token of a listener named here, when it has one, is read from CARDINAL_MANAGEMENT_TOKEN in the CLI's environment and sent to this machine only."`
	Protocol      string `json:"protocol,omitempty"       jsonschema_description:"Debug service to speak: 'v2' for a shard built on the new runtime, 'v1' for the first Cardinal. 'auto' (the default) asks the shard."                                                                                                                                                                                                                                                                                                                                                                                                            jsonschema:"enum=auto,enum=v1,enum=v2"`
}

// DebugControlOutput is the structured output for the debug_control tool.
type DebugControlOutput struct {
	Operation  string `json:"operation"          jsonschema_description:"The operation that was applied"`
	TickHeight uint64 `json:"tick_height"        jsonschema_description:"Current tick height; meaningful for pause and step, 0 for resume and reset"`
	Status     string `json:"status"             jsonschema_description:"Human-readable result, e.g. 'paused at tick 42'"`
	Protocol   string `json:"protocol,omitempty" jsonschema_description:"'v2' when the shard is built on the new runtime"`
}

// registerDebugControlTool registers the debug_control tool. It drives a
// Cardinal shard's debug lifecycle (pause/resume/step/reset) by dialing the
// shard's DebugService directly through the local edge.
func (s *mcpServer) registerDebugControlTool(srv *server.MCPServer) {
	debugControlTool := mcp.NewTool(
		"debug_control",
		mcp.WithDescription(
			"Drive a Cardinal shard's debug lifecycle: "+
				"pause (halt ticking), resume (continue after a pause), step (advance one tick, requires "+
				"paused), or reset (restore the pre-tick-0 state, requires paused). Pause and step return "+
				"the current tick height. Requires a running world. Pair with the get_state tool to "+
				"inspect the world's entities while paused. A shard built on the new runtime is reached "+
				"at its management listener (management_url) and recognised by asking it (see "+
				"protocol): there reset needs the game to include host.DebugModule().",
		),
		mcp.WithInputSchema[DebugControlInput](),
		mcp.WithOutputSchema[DebugControlOutput](),
	)
	srv.AddTool(debugControlTool, strictToolHandler(s.debugControlHandler))
}

// debugControlHandler applies a debug operation to a shard's DebugService.
func (s *mcpServer) debugControlHandler(
	ctx context.Context,
	_ mcp.CallToolRequest,
	args DebugControlInput,
) (DebugControlOutput, error) {
	op := strings.ToLower(strings.TrimSpace(args.Operation))
	switch op {
	case debugOpPause, debugOpResume, debugOpStep, debugOpReset:
	default:
		return DebugControlOutput{}, eris.Errorf(
			"operation must be one of pause, resume, step, reset; got %q", args.Operation)
	}

	if args.Ticks < 0 {
		return DebugControlOutput{}, eris.Errorf("ticks must not be negative; got %d", args.Ticks)
	}

	ctx, cancel := ensureDeadline(ctx, defaultCommandTimeout)
	defer cancel()

	target := debugTargetArgs{
		shardID:       args.ShardID,
		instanceName:  args.InstanceName,
		project:       args.Project,
		shardURL:      args.ShardURL,
		managementURL: args.ManagementURL,
	}

	v2, err := s.worlds.dialV2(ctx, target, args.Protocol)
	if err != nil {
		return DebugControlOutput{}, err
	}

	var client cardinalv1connect.DebugServiceClient

	if v2 != nil {
		// A v2 shard answers in the v1 service's shape, so the operations below are written once.
		client = debug.NewV2Client(v2.client.Debug)
	} else if client, _, err = s.worlds.dialShardDebugService(ctx, target); err != nil {
		return DebugControlOutput{}, err
	}

	shardID := strings.TrimSpace(args.ShardID)

	var tickHeight uint64

	switch op {
	case debugOpPause:
		res, err := client.Pause(ctx, connect.NewRequest(&cardinalv1.PauseRequest{}))
		if err != nil {
			return DebugControlOutput{}, eris.Wrapf(err, "failed to pause shard %q", shardID)
		}

		tickHeight = res.Msg.GetTickHeight()
	case debugOpResume:
		if _, err := client.Resume(ctx, connect.NewRequest(&cardinalv1.ResumeRequest{})); err != nil {
			return DebugControlOutput{}, eris.Wrapf(err, "failed to resume shard %q", shardID)
		}
	case debugOpStep:
		// One tick unless more were asked for: one request on a v2 shard, one per tick on v1.
		tickHeight, err = debug.StepN(ctx, client, uint32(max(args.Ticks, 1)))
		if err != nil {
			return DebugControlOutput{}, eris.Wrapf(err, "failed to step shard %q", shardID)
		}
	// debugOpReset. Default to satisfy Qodana error
	default:
		if _, err := client.Reset(ctx, connect.NewRequest(&cardinalv1.ResetRequest{})); err != nil {
			return DebugControlOutput{}, eris.Wrapf(err, "failed to reset shard %q", shardID)
		}
	}

	out := DebugControlOutput{
		Operation:  op,
		TickHeight: tickHeight,
		Status:     debugStatusMessage(op, tickHeight),
	}

	if v2 != nil {
		out.Protocol = protocolV2

		// A v2 shard is reset by two ticks, the one that wipes the run and the one that runs its
		// Init systems, and stands paused after them.
		if op == debugOpReset {
			if tick, _, err := v2.client.Status(ctx); err == nil {
				out.TickHeight = tick
				out.Status = fmt.Sprintf("reset: the run was wiped and its Init systems ran; paused at tick %d", tick)
			}
		}
	}

	return out, nil
}

// debugStatusMessage builds a human-readable summary of the applied operation.
func debugStatusMessage(op string, tickHeight uint64) string {
	switch op {
	case debugOpPause:
		return fmt.Sprintf("paused at tick %d", tickHeight)
	case debugOpStep:
		return fmt.Sprintf("stepped to tick %d", tickHeight)
	case debugOpResume:
		return "resumed"
	case debugOpReset:
		return "reset to pre-tick-0 state"
	default:
		return op
	}
}
