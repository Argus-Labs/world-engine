package debugger

import (
	"context"

	"github.com/argus-labs/world-engine/cli/internal/debug"
	"github.com/argus-labs/world-engine/cli/internal/telemetry"
)

type ResumeCmd struct {
	Connection `embed:""`
}

func (c *ResumeCmd) Run(ctx context.Context) error {
	telemetry.PosthogCaptureEvent("resume-world-command", map[string]any{
		telemetryInstancesKey: c.Instances,
	})

	return c.run(ctx, "resume", debug.Resume)
}
