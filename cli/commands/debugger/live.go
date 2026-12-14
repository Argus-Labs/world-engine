package debugger

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	worldv2 "github.com/argus-labs/world-engine/proto/gen/go/worldengine/world/v2"

	"github.com/argus-labs/world-engine/cli/internal/clierr"
	"github.com/argus-labs/world-engine/cli/internal/shardclient"
)

// Live selects exactly one World shard. In particular, a send must never fan out.
type Live struct {
	Endpoint `embed:""`

	Instance string `help:"Docker instance ID, required when several are configured"`
}

func (c Live) client(ctx context.Context, api string) (*shardclient.Client, error) {
	if c.Instance != "" && (c.Local || c.URL != "") {
		return nil, errors.New("--instance selects a Docker shard and cannot be combined with --url or --local")
	}

	targets, err := c.targets(ctx, []string{c.Instance})
	if err != nil {
		return nil, err
	}

	if len(targets) != 1 {
		return nil, errors.New("select one shard with --instance, or use --local for world dev")
	}

	target := targets[0]
	if target.api != "" {
		if api != "" {
			return nil, errors.New("--api requires --url or --local")
		}

		if target.at.URL == "" {
			return nil, fmt.Errorf("no management listener for %s; check world status", target.instanceID)
		}

		return shardclient.New(target.api, target.at), nil
	}

	if c.Local && api == "" {
		api = "http://127.0.0.1:5000"
	}

	return shardclient.New(api, shardclient.Management{URL: target.url, Token: c.Token}), nil
}

// The protobuf JSON mapping preserves full-width entity IDs and tick heights.
func printJSON(msg proto.Message) error {
	opts := protojson.MarshalOptions{UseProtoNames: true, EmitDefaultValues: true}

	data, err := opts.Marshal(msg)
	if err != nil {
		return err
	}

	_, err = fmt.Fprintln(os.Stdout, string(data))

	return err
}

type InspectCmd struct {
	Live `embed:""`

	Type string `arg:"" optional:"" help:"Show the JSON schema of one wire type, e.g. game.AttackPlayer"`
}

func (c *InspectCmd) Run(ctx context.Context) error {
	client, err := c.client(ctx, "")
	if err != nil {
		return err
	}

	desc, err := client.Describe(ctx)
	if err != nil {
		return err
	}

	if c.Type == "" {
		if c.JSON {
			return printJSON(desc.IntrospectResponse)
		}

		return printOverview(os.Stdout, desc.IntrospectResponse)
	}

	schema, err := desc.Schema.JSONSchema(c.Type)
	if err != nil {
		return err
	}

	enc := json.NewEncoder(os.Stdout)
	if !c.JSON {
		enc.SetIndent("", "  ")
	}

	return enc.Encode(schema)
}

type StateCmd struct {
	Live `embed:""`

	Types      []string `arg:"" optional:"" help:"Only include these wire types"`
	NoEntities bool     `                   help:"Omit entity metadata"`
}

func (c *StateCmd) Run(ctx context.Context) error {
	client, err := c.client(ctx, "")
	if err != nil {
		return err
	}

	state, err := client.Debug.GetState(
		ctx,
		connect.NewRequest(&worldv2.GetStateRequest{Types: c.Types, OmitEntities: c.NoEntities}),
	)
	if err != nil {
		return fmt.Errorf("read shard state: %w", err)
	}

	if c.JSON {
		return printJSON(state.Msg)
	}

	return printState(os.Stdout, state.Msg, len(c.Types) > 0)
}

type SendCmd struct {
	Live `embed:""`

	Command string `arg:"" help:"Command wire name"`
	Payload string `arg:"" help:"Command payload as JSON"                       optional:"" default:"{}"`
	Player  string `       help:"Dev player ID"                                                          required:""`
	API     string `       help:"Player endpoint for a custom --url or --local"                                      name:"api"`
}

func (c *SendCmd) Run(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, shardclient.RPCTimeout)
	defer cancel()

	client, err := c.client(ctx, c.API)
	if err != nil {
		return err
	}

	if client.URL == "" {
		return errors.New("pass --api with the player endpoint, or use --local for world dev")
	}

	desc, err := client.Describe(ctx)
	if err != nil {
		return err
	}

	name, reply, err := client.SendCommand(
		ctx,
		desc,
		c.Player,
		c.Command,
		[]byte(c.Payload),
		shardclient.AsPlayer(c.Player),
	)
	if err != nil {
		return err
	}

	status := reply.CodeName()
	if reply.Queued {
		status = "queued"
	}

	if c.JSON {
		out := struct {
			Command string `json:"command"`
			Status  string `json:"status"`
			Tick    uint64 `json:"tick"`
			Message string `json:"message,omitempty"`
		}{name, status, reply.Tick, reply.Message}
		if err := json.NewEncoder(os.Stdout).Encode(out); err != nil {
			return err
		}
	} else {
		fmt.Fprintf(os.Stdout, "%s %s at tick %d", name, status, reply.Tick)

		if reply.Message != "" {
			fmt.Fprint(os.Stdout, " ", reply.Message)
		}

		fmt.Fprintln(os.Stdout)
	}

	if !reply.Queued && !reply.OK() {
		return clierr.NewSilent(fmt.Errorf("%s: %s", name, status))
	}

	return nil
}
