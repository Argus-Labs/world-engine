package mcp

import (
	"context"
	"fmt"
	"net/http"
	"os"

	"connectrpc.com/connect"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
	"github.com/rotisserie/eris"

	cardinalv1 "github.com/argus-labs/world-engine/proto/gen/go/worldengine/cardinal/v1"

	worldtoml "github.com/argus-labs/world-engine/cli/pkg/toml"

	"github.com/argus-labs/world-engine/proto/gen/go/worldengine/cardinal/v1/cardinalv1connect"
	iscv1 "github.com/argus-labs/world-engine/proto/gen/go/worldengine/isc/v1"
)

// SendCommandInput is the structured input for the send_command tool.
type SendCommandInput struct {
	ShardID       string `json:"shard_id"                 jsonschema_description:"ID of the shard to send the command to (a shard running on local Docker)"`
	InstanceName  string `json:"instance_name,omitempty"  jsonschema_description:"Specific pool instance to target (e.g., 'game-2', 'game 2', '2'); defaults to the shard's first instance. Each instance is a distinct container with its own state."`
	Organization  string `json:"organization,omitempty"   jsonschema_description:"Ignored: since the organization left a shard's address, project alone identifies the world"`
	Project       string `json:"project,omitempty"        jsonschema_description:"Project (auto-derived from the running containers when omitted)"`
	CommandName   string `json:"command_name"             jsonschema_description:"Name of the command to execute (e.g., 'create-player', 'player-attack')"`
	Payload       string `json:"payload"                  jsonschema_description:"JSON payload for the command as a JSON-stringified object (a string containing a serialized JSON object, not a bare object). Serialize the command input object to a JSON string and pass that string here so large int64/uint64 values (e.g. nanosecond timestamps, large IDs) survive the MCP transport without float64 rounding."`
	ShardURL      string `json:"shard_url,omitempty"      jsonschema_description:"Cardinal shard API URL; auto-resolved (per instance) from the running containers when omitted. When set, Docker is not contacted: pair it with instance_name (the exact instance, e.g. 'game-2') when targeting a non-default instance so the request address matches the shard. Also pass project to skip the container lookup entirely; otherwise it is still auto-resolved from the containers."`
	ManagementURL string `json:"management_url,omitempty" jsonschema_description:"For a shard on the new runtime: its management listener, which serves its debug service and is not the address players reach: http:// and the management_address the shard logs (http://127.0.0.1:5001 by default). Not needed for a shard of the running world: without it such a shard is reached at the management listener its container publishes, with the token the container keeps. The token of a listener named here, when it has one, is read from CARDINAL_MANAGEMENT_TOKEN in the CLI's environment and sent to this machine only. shard_url stays the address players reach, which the command is sent to."`
	PlayerID      string `json:"player_id,omitempty"      jsonschema_description:"Player ID for dev auth (defaults to mcp-dev-player)"`
	Protocol      string `json:"protocol,omitempty"       jsonschema_description:"Service to speak: 'v2' for a shard built on the new runtime, 'v1' for the first Cardinal. 'auto' (the default) asks the shard. On a v2 shard command_name is the command's wire name as introspect lists it ('game.CreatePlayer', or 'CreatePlayer' when only one module has one), the payload's fields are the Go field names, and the shard's reply to the command is returned."                                                                                                                                                                                                                                        jsonschema:"enum=auto,enum=v1,enum=v2"`
}

// SendCommandOutput is the structured output for the send_command tool.
type SendCommandOutput struct {
	ShardID      string `json:"shard_id"`
	InstanceName string `json:"instance_name"           jsonschema_description:"The pool instance (container) this command was routed to"`
	CommandName  string `json:"command_name"`
	Message      string `json:"message,omitempty"`
	Protocol     string `json:"protocol,omitempty"      jsonschema_description:"'v2' when the shard is built on the new runtime; the fields below are then set"`
	Reply        string `json:"reply,omitempty"         jsonschema_description:"v2 only: what the shard made of the command: 'ok' (it ran), 'rejected' (its system or the rate limit refused it; reply_message says why), 'forbidden', 'unknown', 'malformed', 'unhandled', 'internal', or 'queued' (the shard is paused and has taken the command; it runs in the next tick)"`
	ReplyMessage string `json:"reply_message,omitempty" jsonschema_description:"v2 only: the message of a reply that is not 'ok'"`
	TickHeight   uint64 `json:"tick_height,omitempty"   jsonschema_description:"v2 only: the tick that ran the command, or the tick a paused shard stands at"`
}

// registerSendCommandTool registers the send_command tool.
// It sends a command directly to a specific Cardinal shard.
func (s *mcpServer) registerSendCommandTool(srv *server.MCPServer) {
	sendCommandTool := mcp.NewTool(
		"send_command",
		mcp.WithDescription(
			"Send a command to a Cardinal shard. Commands are mutations that trigger game logic (e.g., "+
				"create-player, player-attack). Requires a running world. NOTE: Command names must match "+
				"the shard's registered names (e.g., 'create-player' not 'CreatePlayer'). Call the "+
				"introspect tool first to list the commands and their payload schemas — it reflects what "+
				"the running shard actually accepts, which grepping the source does not (unwired or "+
				"not-yet-deployed commands). One introspect per session is enough; its results only go "+
				"stale when a reload changes the shard's registered types. A shard built on the new runtime "+
				"is described by its management listener (management_url) and takes the command at "+
				"shard_url, the address players reach (see protocol): its commands go by wire name, such "+
				"as 'game.CreatePlayer', and the shard's reply to the command is returned.",
		),
		mcp.WithInputSchema[SendCommandInput](),
		mcp.WithOutputSchema[SendCommandOutput](),
	)
	srv.AddTool(sendCommandTool, strictToolHandler(s.sendCommandHandler))
}

// sendCommandHandler sends a command directly to the specified Cardinal shard.
func (s *mcpServer) sendCommandHandler(
	ctx context.Context,
	_ mcp.CallToolRequest,
	args SendCommandInput,
) (SendCommandOutput, error) {
	if err := args.validate(); err != nil {
		return SendCommandOutput{}, eris.Wrap(err, "failed to validate send command input")
	}

	ctx, cancel := ensureDeadline(ctx, defaultCommandTimeout)
	defer cancel()

	// A shard on the new runtime takes commands on its session service, in its own encoding.
	v2, err := s.worlds.dialV2(ctx, debugTargetArgs{
		shardID:       args.ShardID,
		instanceName:  args.InstanceName,
		project:       args.Project,
		shardURL:      args.ShardURL,
		managementURL: args.ManagementURL,
	}, args.Protocol)
	if err != nil {
		return SendCommandOutput{}, eris.Wrap(err, "failed to resolve command target")
	}

	if v2 != nil {
		return sendCommandV2(ctx, v2, args)
	}

	// Resolve the shard's project from the container labels (no world.toml). The
	// organization is not part of the address any more.
	project, err := s.worlds.resolveShardWorld(ctx, args.ShardID, args.Project)
	if err != nil {
		return SendCommandOutput{}, eris.Wrap(err, "failed to resolve command world")
	}

	// Resolve how to reach the target pool instance (a specific container) and the
	// address the shard validates against. Empty instance_name resolves to the
	// shard's first instance, preserving prior behavior; each instance has its own
	// edge route and its own ECS state.
	target, err := s.worlds.resolveShardTarget(
		ctx, args.ShardID, args.InstanceName, args.ShardURL, project,
	)
	if err != nil {
		return SendCommandOutput{}, eris.Wrap(err, "failed to resolve command target")
	}

	// Validate against the deployed schema before encoding the domain MessagePack payload.
	commandSchema, err := fetchCommandSchema(ctx, target.shardURL, args.CommandName)
	if err != nil {
		return SendCommandOutput{}, eris.Wrap(err, "failed to fetch command schema")
	}

	payloadBytes, err := encodeCommandPayload(commandSchema, args.Payload)
	if err != nil {
		return SendCommandOutput{}, eris.Wrapf(err, "failed to encode payload for command %q", args.CommandName)
	}

	// Refuse rather than silently drop the token: a caller that pinned shard_url at a
	// remote host and exported WORLD_ARGUS_TOKEN would otherwise get a puzzling 401, and
	// the token must not travel there either way.
	if os.Getenv(argusTokenEnv) != "" && !isLocalShardURL(target.shardURL) {
		return SendCommandOutput{}, eris.Errorf(
			"refusing to send %s to %q: the token is only used for worlds on this machine",
			argusTokenEnv, target.shardURL)
	}

	client := cardinalv1connect.NewCardinalServiceClient(
		&http.Client{Timeout: defaultCommandTimeout},
		target.shardURL,
		connect.WithInterceptors(&devAuthInterceptor{playerID: args.PlayerID, target: target.shardURL}),
	)

	req := connect.NewRequest(&cardinalv1.SendCommandRequest{
		Command: &iscv1.Command{
			Name:    args.CommandName,
			Address: target.address,
			Payload: payloadBytes,
		},
	})

	_, err = client.SendCommand(ctx, req)
	if err != nil {
		return SendCommandOutput{}, eris.Wrapf(
			authHint(err),
			"failed to send command %q to shard instance %q",
			args.CommandName,
			target.instanceName,
		)
	}

	return SendCommandOutput{
		ShardID:      args.ShardID,
		InstanceName: target.instanceName,
		CommandName:  args.CommandName,
		Message: fmt.Sprintf(
			"Successfully sent %s command to shard instance %s",
			args.CommandName,
			target.instanceName,
		),
	}, nil
}

func (s *SendCommandInput) validate() error {
	shardID, err := requireShardID(s.ShardID)
	if err != nil {
		return err
	}

	s.ShardID = shardID
	if s.CommandName == "" {
		return eris.New("command_name is required")
	}
	// Use defaults for optional fields (ShardURL is resolved in the handler).
	if s.PlayerID == "" {
		s.PlayerID = defaultDevPlayerID
	}

	if s.Payload == "" {
		s.Payload = "{}"
	}

	return nil
}

// authHint explains an argus world's rejection: the dev header it would normally send
// is not a credential there, so say what to do instead of leaving a bare 401.
func authHint(err error) error {
	if connect.CodeOf(err) != connect.CodeUnauthenticated || os.Getenv(argusTokenEnv) != "" {
		return err
	}

	return eris.Wrapf(
		err,
		"this world authenticates players with Argus Auth; export %s=<token> or set [auth] mode = %q in world.toml and start the world again",
		argusTokenEnv,
		worldtoml.AuthModeDev,
	)
}
