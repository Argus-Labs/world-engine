package debugger

import (
	"context"

	"github.com/argus-labs/world-engine/cli/internal/debug"
	"github.com/argus-labs/world-engine/cli/internal/telemetry"
)

type PauseCmd struct {
	Connection `embed:""`

	Instances []string `name:"shards" aliases:"shard-id,instances" help:"Shard IDs to pause, e.g. game or game-2. Repeatable or comma-separated; pauses every shard if omitted."`
}

func (c *PauseCmd) Run(ctx context.Context) error {
	telemetry.PosthogCaptureEvent("pause-cardinal-command", map[string]any{
		"instances": c.Instances,
	})

	return c.run(ctx, c.Instances, "pause", debug.Pause)
}
