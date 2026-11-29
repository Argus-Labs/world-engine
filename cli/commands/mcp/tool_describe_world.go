package mcp

import (
	"context"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
)

// DescribeWorldInput is the input for describe_world; it reads Docker, not a local path.
type DescribeWorldInput struct {
	Project string `json:"project,omitempty" jsonschema_description:"World project to describe (defaults to the world.toml in the working directory)"`
}

// DescribeWorldOutput summarizes the worlds running on local Docker.
type DescribeWorldOutput struct {
	Worlds []DescribedWorld `json:"worlds" jsonschema_description:"Worlds currently deployed on local Docker"`
}

// DescribedWorld is one deployed world and its shards.
type DescribedWorld struct {
	Organization string   `json:"organization"`
	Project      string   `json:"project"`
	Shards       []string `json:"shards"`
}

// registerDescribeWorldTool registers the describe_world tool. It lists the
// project's deployed shards, read from its container labels.
func (s *mcpServer) registerDescribeWorldTool(srv *server.MCPServer) {
	describeWorldTool := mcp.NewTool(
		"describe_world",
		mcp.WithDescription(
			"List the world deployed for a project on local Docker (organization, project, and shards), "+
				"read from its container labels. Requires a running world.",
		),
		mcp.WithInputSchema[DescribeWorldInput](),
		mcp.WithSchemaAdditionalProperties(false),
		mcp.WithOutputSchema[DescribeWorldOutput](),
	)
	srv.AddTool(describeWorldTool, strictToolHandler(s.describeWorldHandler))
}

// describeWorldHandler returns the deployed world and its running shards.
func (s *mcpServer) describeWorldHandler(
	ctx context.Context,
	_ mcp.CallToolRequest,
	args DescribeWorldInput,
) (DescribeWorldOutput, error) {
	ctx, cancel := ensureDeadline(ctx, defaultCommandTimeout)
	defer cancel()

	shards, err := s.worlds.deployedShards(ctx, args.Project)
	if err != nil {
		return DescribeWorldOutput{}, err
	}

	if len(shards) == 0 {
		return DescribeWorldOutput{Worlds: []DescribedWorld{}}, nil
	}

	ids := make([]string, len(shards))
	for i, sh := range shards {
		ids[i] = sh.ShardID
	}

	return DescribeWorldOutput{
		Worlds: []DescribedWorld{{
			Organization: shards[0].Organization,
			Project:      shards[0].Project,
			Shards:       ids,
		}},
	}, nil
}
