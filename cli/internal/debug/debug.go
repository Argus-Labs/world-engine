// Package debug drives a World shard's tick controls over DebugService.
// It lives here rather than in the debugger command because the log viewer runs
// the same operations from its hotkeys — one definition means a hotkey and
// `world debug <op>` cannot diverge.
package debug

import (
	"context"
	"fmt"
	"net/http"
	"time"

	"connectrpc.com/connect"
	"github.com/rotisserie/eris"

	cardinalv1 "github.com/argus-labs/world-engine/proto/gen/go/worldengine/cardinal/v1"
	"github.com/argus-labs/world-engine/proto/gen/go/worldengine/cardinal/v1/cardinalv1connect"
)

// Result includes the exact tick when the operation returned one, including tick zero.
type Result struct {
	Message    string  `json:"message"`
	Tick       *uint64 `json:"tick,omitempty"`
	AutoPaused bool    `json:"auto_paused,omitempty"`
}

// Action applies one debug operation to an instance.
type Action func(
	ctx context.Context,
	client cardinalv1connect.DebugServiceClient,
	instanceID string,
) (Result, error)

// ClientTimeout bounds a single debug RPC.
const ClientTimeout = 30 * time.Second

// NewClient dials a shard instance's DebugService. It is unauthenticated in
// dev, so there is no sign-in step.
func NewClient(url string) cardinalv1connect.DebugServiceClient {
	return cardinalv1connect.NewDebugServiceClient(&http.Client{Timeout: ClientTimeout}, url)
}

// Pause stops an instance from ticking.
func Pause(
	ctx context.Context, client cardinalv1connect.DebugServiceClient, instanceID string,
) (Result, error) {
	resp, err := client.Pause(ctx, connect.NewRequest(&cardinalv1.PauseRequest{}))
	if err != nil {
		return Result{}, err
	}

	tick := resp.Msg.GetTickHeight()

	return Result{Message: fmt.Sprintf("Paused instance %q at tick %d", instanceID, tick), Tick: &tick}, nil
}

// Resume starts a paused instance ticking again.
func Resume(
	ctx context.Context, client cardinalv1connect.DebugServiceClient, instanceID string,
) (Result, error) {
	if _, err := client.Resume(ctx, connect.NewRequest(&cardinalv1.ResumeRequest{})); err != nil {
		return Result{}, err
	}

	return Result{Message: fmt.Sprintf("Resumed instance %q", instanceID)}, nil
}

// Step advances an instance by one tick, pausing it first if necessary.
func Step(
	ctx context.Context, client cardinalv1connect.DebugServiceClient, instanceID string,
) (Result, error) {
	return StepTicks(1)(ctx, client, instanceID)
}

// StepTicks advances a paused shard, pausing it first if necessary.
func StepTicks(ticks uint32) Action {
	return func(ctx context.Context, client cardinalv1connect.DebugServiceClient, instanceID string) (Result, error) {
		var tick uint64

		paused, err := runWithAutoPause(ctx, client, instanceID, func() error {
			var err error

			tick, err = stepN(ctx, client, ticks)

			return err
		})
		if err != nil {
			if paused {
				return Result{AutoPaused: true}, eris.Wrapf(err, "instance %q was paused, but step failed", instanceID)
			}

			return Result{}, err
		}

		verb := "Stepped"
		if paused {
			verb = "Paused and stepped"
		}

		count := ""
		if ticks > 1 {
			count = fmt.Sprintf(" %d ticks", ticks)
		}

		return Result{
			Message:    fmt.Sprintf("%s instance %q%s to tick %d", verb, instanceID, count, tick),
			Tick:       &tick,
			AutoPaused: paused,
		}, nil
	}
}

// Reset clears an instance, pausing it first if necessary.
func Reset(
	ctx context.Context, client cardinalv1connect.DebugServiceClient, instanceID string,
) (Result, error) {
	autoPaused, err := runWithAutoPause(ctx, client, instanceID, func() error {
		_, err := client.Reset(ctx, connect.NewRequest(&cardinalv1.ResetRequest{}))
		return err
	})
	if err != nil {
		if autoPaused {
			return Result{AutoPaused: true}, eris.Wrapf(err, "instance %q was paused, but reset failed", instanceID)
		}

		return Result{}, err
	}

	if autoPaused {
		return Result{AutoPaused: true, Message: fmt.Sprintf("Paused and reset instance %q", instanceID)}, nil
	}

	return Result{Message: fmt.Sprintf("Reset instance %q", instanceID)}, nil
}

// runWithAutoPause retries action once after a failed-precondition response,
// pausing the instance first.
func runWithAutoPause(
	ctx context.Context,
	client cardinalv1connect.DebugServiceClient,
	instanceID string,
	action func() error,
) (bool, error) {
	err := action()
	if err == nil {
		return false, nil
	}

	if connect.CodeOf(err) != connect.CodeFailedPrecondition {
		return false, err
	}

	if _, err := client.Pause(ctx, connect.NewRequest(&cardinalv1.PauseRequest{})); err != nil {
		return false, eris.Wrapf(err, "pause instance %q first", instanceID)
	}

	return true, action()
}
