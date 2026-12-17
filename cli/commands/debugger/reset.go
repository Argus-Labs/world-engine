package debugger

import (
	"context"

	"github.com/argus-labs/world-engine/cli/internal/debug"
	"github.com/argus-labs/world-engine/cli/internal/telemetry"
)

type ResetCmd struct {
	Connection `embed:""`
}

func (c *ResetCmd) Run(ctx context.Context) error {
	telemetry.PosthogCaptureEvent("reset-world-command", map[string]any{
		telemetryInstancesKey: c.Instances,
	})

	return c.run(ctx, "reset", debug.Reset)
}
