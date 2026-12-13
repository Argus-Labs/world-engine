package debugger

import (
	"context"
	"errors"

	"github.com/argus-labs/world-engine/cli/internal/debug"
	"github.com/argus-labs/world-engine/cli/internal/telemetry"
)

type StepCmd struct {
	Connection `embed:""`

	Instances []string `name:"shards" aliases:"shard-id,instances" help:"Shard IDs to step, e.g. game or game-2. Repeatable or comma-separated; steps every shard if omitted."`
	Ticks     uint32   `name:"ticks"                               help:"How many ticks to run"                                                                                default:"1"`
}

func (c *StepCmd) Run(ctx context.Context) error {
	if c.Ticks == 0 {
		return errors.New("--ticks must be positive")
	}

	telemetry.PosthogCaptureEvent("step-world-command", map[string]any{
		"instances": c.Instances,
	})

	return c.run(ctx, c.Instances, "step", debug.StepTicks(c.Ticks))
}
