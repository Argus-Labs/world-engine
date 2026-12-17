package debugger

import (
	"context"

	"github.com/argus-labs/world-engine/cli/internal/debug"
	"github.com/argus-labs/world-engine/cli/internal/telemetry"
)

type PauseCmd struct {
	Endpoint `embed:"" set:"dockerScope=Use every Docker instance in this project"`
}

func (c *PauseCmd) Run(ctx context.Context) error {
	telemetry.PosthogCaptureEvent("pause-world-command", map[string]any{
		telemetryInstancesKey: c.Instances,
	})

	return c.run(ctx, "pause", debug.Pause)
}
