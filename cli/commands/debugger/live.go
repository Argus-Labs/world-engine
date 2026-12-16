package debugger

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	worldv2 "github.com/argus-labs/world-engine/proto/gen/go/worldengine/world/v2"

	"github.com/argus-labs/world-engine/cli/internal/clierr"
	"github.com/argus-labs/world-engine/cli/internal/shardclient"
)

// A send must never fan out. Inspection and state also need one schema.
func (c *Endpoint) client(ctx context.Context, api string) (*shardclient.Client, error) {
	const chooseOne = "select one Docker shard with --instance ID"
	if len(c.Instances) > 1 {
		return nil, clierr.WithExitCode(errors.New(chooseOne), clierr.ExitUsage)
	}

	if len(c.Instances) > 0 && !c.Docker {
		return nil, clierr.WithExitCode(
			errors.New("--instance cannot be combined with --url or --local"),
			clierr.ExitUsage,
		)
	}

	targets, err := c.targets(ctx)
	if err != nil {
		return nil, err
	}

	if len(targets) != 1 {
		return nil, clierr.WithExitCode(errors.New(chooseOne), clierr.ExitUsage)
	}

	target := targets[0]
	if target.api != "" {
		if target.at.URL == "" {
			return nil, fmt.Errorf("no management listener for %s; check world status", target.instanceID)
		}

		return shardclient.New(target.api, target.at), nil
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
	Endpoint `embed:""`

	Type string `arg:"" optional:"" help:"Show a JSON schema, e.g. Health or game.Health"`
}

func (c *InspectCmd) Run(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, shardclient.RPCTimeout)
	defer cancel()

	client, err := c.client(ctx, "")
	if err != nil {
		return err
	}

	desc, err := client.Describe(ctx)
	if err != nil {
		return c.managementError(err)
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
	Endpoint `embed:""`

	Types      []string `arg:"" optional:"" help:"Only include these types, e.g. Health or game.Health"`
	NoEntities bool     `                   help:"Omit entity metadata"`
}

func (c *StateCmd) Run(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, shardclient.RPCTimeout)
	defer cancel()

	client, err := c.client(ctx, "")
	if err != nil {
		return err
	}

	// Keep fully qualified queries to one RPC. Resolve short names against
	// the live schema before asking the server to filter its state.
	var desc *shardclient.Description

	types := make([]string, len(c.Types))
	for i, name := range c.Types {
		if strings.Contains(name, ".") {
			types[i] = name
			continue
		}

		if desc == nil {
			desc, err = client.Describe(ctx)
			if err != nil {
				return c.managementError(err)
			}
		}

		types[i], err = desc.Schema.ResolveState(name)
		if err != nil {
			return err
		}
	}

	state, err := client.Debug.GetState(
		ctx,
		connect.NewRequest(&worldv2.GetStateRequest{Types: types, OmitEntities: c.NoEntities}),
	)
	if err != nil {
		return fmt.Errorf("read shard state: %w", c.managementError(err))
	}

	if c.JSON {
		return printJSON(state.Msg)
	}

	return printState(os.Stdout, state.Msg, len(c.Types) > 0)
}

type SendCmd struct {
	Endpoint `embed:""`

	Command string `arg:"" help:"Command name (e.g. Collect or game.Collect)"`
	Payload string `arg:"" help:"Command payload as JSON (default {})"        optional:"" default:"{}"`
	Player  string `       help:"Dev player ID (default ${default})"                      default:"dev" short:"p" placeholder:"ID"`
	API     string `       help:"Player URL when using a custom server"                                           placeholder:"URL" name:"api"`
}

func (c *SendCmd) playerURL() (string, error) {
	switch {
	case c.Docker && c.API != "":
		return "", errors.New("--api cannot be used with Docker")
	case c.Docker || c.API != "":
		return c.API, nil
	case c.URL != "":
		return "", errors.New("pass --api with the player endpoint when using --url")
	default:
		return devURL("WORLD_LISTEN", "127.0.0.1:5000", "--api")
	}
}

func (c *SendCmd) Run(ctx context.Context) error {
	api, err := c.playerURL()
	if err != nil {
		return clierr.WithExitCode(err, clierr.ExitUsage)
	}

	ctx, cancel := context.WithTimeout(ctx, shardclient.RPCTimeout)
	defer cancel()

	client, err := c.client(ctx, api)
	if err != nil {
		return err
	}

	desc, err := client.Describe(ctx)
	if err != nil {
		return c.managementError(err)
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
