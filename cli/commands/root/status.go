package root

import (
	"context"
	"encoding/json"
	"fmt"
	"os"

	"github.com/argus-labs/world-engine/cli/pkg/docker"
	"github.com/argus-labs/world-engine/cli/pkg/docker/service"
	"github.com/argus-labs/world-engine/cli/pkg/local"
	"github.com/argus-labs/world-engine/cli/pkg/worldstatus"
)

type StatusCmd struct {
	JSON bool `name:"json" help:"Print the project and all shard instances as JSON"`
}

func (c *StatusCmd) Run(ctx context.Context) error {
	return withWorldRuntime(
		ctx,
		worldRuntimeOpts{},
		func(rt *local.Runtime, cfg *service.Config, _ *docker.Client) error {
			pools, err := rt.Status(ctx)
			if err != nil {
				return err
			}

			if c.JSON {
				return json.NewEncoder(os.Stdout).Encode(struct {
					Project      string                   `json:"project"`
					Organization string                   `json:"organization"`
					Pools        []worldstatus.PoolStatus `json:"pools"`
				}{cfg.WorldToml.Project, cfg.WorldToml.Organization, pools})
			}

			for _, p := range pools {
				ready := 0

				for _, instance := range p.Instances {
					if instance.Ready {
						ready++
					}
				}

				fmt.Fprintf(os.Stdout, "%s  %s  %d/%d ready\n", p.ShardID, p.Phase, ready, p.PoolSize)
			}

			return nil
		},
	)
}
