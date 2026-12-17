// Package debug drives a World shard's tick controls over DebugService.
// The CLI commands and the log viewer's hotkeys share the same operations.
package debug

import (
	"context"
	"errors"
	"fmt"

	"connectrpc.com/connect"

	worldv2 "github.com/argus-labs/world-engine/proto/gen/go/worldengine/world/v2"
	"github.com/argus-labs/world-engine/proto/gen/go/worldengine/world/v2/worldv2connect"

	"github.com/argus-labs/world-engine/cli/internal/shardclient"
)

// resetTicks is how many ticks a reset takes on a World shard: the tick that takes the request
// wipes the run, and the next runs the Init systems.
const resetTicks = 2

// Result includes the exact tick when the operation returned one, including tick zero.
type Result struct {
	Message    string  `json:"message"`
	Tick       *uint64 `json:"tick,omitempty"`
	AutoPaused bool    `json:"auto_paused,omitempty"`
}

// Action applies one debug operation to an instance.
type Action func(
	ctx context.Context,
	client worldv2connect.DebugServiceClient,
	instanceID string,
) (Result, error)

// Pause stops an instance from ticking.
func Pause(
	ctx context.Context, client worldv2connect.DebugServiceClient, instanceID string,
) (Result, error) {
	resp, err := client.Pause(ctx, connect.NewRequest(&worldv2.PauseRequest{}))
	if err != nil {
		return Result{}, explainNotServed(err, instanceID)
	}

	tick := resp.Msg.GetTickHeight()

	return Result{Message: fmt.Sprintf("Paused instance %q at tick %d", instanceID, tick), Tick: &tick}, nil
}

// Resume starts a paused instance ticking again.
func Resume(
	ctx context.Context, client worldv2connect.DebugServiceClient, instanceID string,
) (Result, error) {
	if _, err := client.Resume(ctx, connect.NewRequest(&worldv2.ResumeRequest{})); err != nil {
		return Result{}, explainNotServed(err, instanceID)
	}

	return Result{Message: fmt.Sprintf("Resumed instance %q", instanceID)}, nil
}

// Step advances an instance by one tick, pausing it first if necessary.
func Step(
	ctx context.Context, client worldv2connect.DebugServiceClient, instanceID string,
) (Result, error) {
	return StepTicks(1)(ctx, client, instanceID)
}

// StepTicks advances a paused shard, pausing it first if necessary.
func StepTicks(ticks uint32) Action {
	return func(ctx context.Context, client worldv2connect.DebugServiceClient, instanceID string) (Result, error) {
		var tick uint64

		paused, err := runWithAutoPause(ctx, client, instanceID, func() error {
			res, err := client.Step(ctx, connect.NewRequest(&worldv2.StepRequest{Ticks: max(ticks, 1)}))
			if err != nil {
				return explainNotServed(err, instanceID)
			}

			tick = res.Msg.GetTickHeight()

			return nil
		})
		if err != nil {
			if paused {
				return Result{AutoPaused: true}, fmt.Errorf(
					"instance %q was paused, but step failed: %w", instanceID, err,
				)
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
//
// A World shard takes a reset as an input of its next tick, whether it is paused or not: that tick
// wipes the run and the one after it runs the Init systems. So the shard must be paused and is
// stepped through both ticks. The game's manifest must include the host's debug module; without it
// the shard answers "unimplemented".
func Reset(
	ctx context.Context, client worldv2connect.DebugServiceClient, instanceID string,
) (Result, error) {
	autoPaused, err := runWithAutoPause(ctx, client, instanceID, func() error {
		return resetPaused(ctx, client, instanceID)
	})
	if err != nil {
		if autoPaused {
			return Result{AutoPaused: true}, fmt.Errorf(
				"instance %q was paused, but reset failed: %w", instanceID, err,
			)
		}

		return Result{}, err
	}

	if autoPaused {
		return Result{AutoPaused: true, Message: fmt.Sprintf("Paused and reset instance %q", instanceID)}, nil
	}

	return Result{Message: fmt.Sprintf("Reset instance %q", instanceID)}, nil
}

func resetPaused(ctx context.Context, client worldv2connect.DebugServiceClient, instanceID string) error {
	_, paused, err := shardclient.DebugStatus(ctx, client)
	if err != nil {
		return explainNotServed(err, instanceID)
	}

	if !paused {
		return connect.NewError(connect.CodeFailedPrecondition, errors.New("the shard is not paused"))
	}

	if _, err := client.Reset(ctx, connect.NewRequest(&worldv2.ResetRequest{})); err != nil {
		if connect.CodeOf(err) == connect.CodeUnimplemented {
			return connect.NewError(connect.CodeUnimplemented, fmt.Errorf(
				"a reset needs server.DebugModule() among the game's modules, and an entry for it in "+
					"world.lock (world gen): %w", err))
		}

		return err
	}

	if _, err := client.Step(ctx, connect.NewRequest(&worldv2.StepRequest{Ticks: resetTicks})); err != nil {
		return connect.NewError(connect.CodeOf(err),
			fmt.Errorf("the reset was requested, but the ticks that carry it out did not run: %w", err))
	}

	return nil
}

// runWithAutoPause retries action once after a failed-precondition response,
// pausing the instance first.
func runWithAutoPause(
	ctx context.Context,
	client worldv2connect.DebugServiceClient,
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

	if _, err := client.Pause(ctx, connect.NewRequest(&worldv2.PauseRequest{})); err != nil {
		return false, fmt.Errorf("pause instance %q first: %w", instanceID, err)
	}

	return true, action()
}

// explainNotServed adds the likeliest cause when an address answers that it does not serve
// DebugService.
func explainNotServed(err error, target string) error {
	if err == nil || !shardclient.NotServed(err) {
		return err
	}

	return connect.NewError(connect.CodeOf(err), fmt.Errorf(
		"%s serves no debug service: a World shard serves it on its management listener, "+
			"never on the address players reach, and only with WORLD_DEBUG=true; the shard logs the "+
			"listener as management_address (WORLD_MANAGEMENT_LISTEN, 127.0.0.1:5001 by default): %w",
		target, err))
}
