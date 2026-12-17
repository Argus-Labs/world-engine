package debugger

import (
	"context"
	"errors"

	"github.com/argus-labs/world-engine/cli/internal/debug"
	"github.com/argus-labs/world-engine/cli/internal/telemetry"
)

type StepCmd struct {
	Endpoint `embed:"" set:"dockerScope=Use every Docker instance in this project"`

	Count *uint32 `arg:"" optional:"" help:"Number of ticks (default 1)"`
	Ticks *uint32 `                   help:"Number of ticks (default 1)" name:"ticks" hidden:""`
}

func (c *StepCmd) count() uint32 {
	if c.Count != nil {
		return *c.Count
	}

	if c.Ticks != nil {
		return *c.Ticks
	}

	return 1
}

func (c *StepCmd) Validate() error {
	if c.Count != nil && c.Ticks != nil {
		return errors.New("give the tick count once, either as an argument or with --ticks")
	}

	if c.count() == 0 {
		return errors.New("tick count must be positive")
	}

	return nil
}

func (c *StepCmd) Run(ctx context.Context) error {
	telemetry.PosthogCaptureEvent("step-world-command", map[string]any{
		telemetryInstancesKey: c.Instances,
	})

	return c.run(ctx, "step", debug.StepTicks(c.count()))
}
