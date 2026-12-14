package debugger

import (
	"context"

	"github.com/argus-labs/world-engine/cli/internal/debug"
	"github.com/argus-labs/world-engine/cli/internal/telemetry"
)

type PauseCmd struct {
	Connection `embed:""`
}

func (c *PauseCmd) Run(ctx context.Context) error {
	telemetry.PosthogCaptureEvent("pause-world-command", map[string]any{
		"instances": c.Instances,
	})

	return c.run(ctx, "pause", debug.Pause)
}
