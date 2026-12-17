package debug

import (
	"context"
	"errors"
	"testing"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	worldv2 "github.com/argus-labs/world-engine/proto/gen/go/worldengine/world/v2"
	"github.com/argus-labs/world-engine/proto/gen/go/worldengine/world/v2/worldv2connect"
)

// fakeDebugClient records calls and can fail the first non-pause one with the
// code a running shard returns.
type fakeDebugClient struct {
	worldv2connect.DebugServiceClient

	calls            []string
	pauseErr         error
	resumeErr        error
	stepErrors       []error
	resetErr         error
	getStateErr      error
	failWhileRunning bool
	paused           bool
	lastStepTicks    uint32
}

func (f *fakeDebugClient) Pause(
	_ context.Context, _ *connect.Request[worldv2.PauseRequest],
) (*connect.Response[worldv2.PauseResponse], error) {
	f.calls = append(f.calls, "pause")
	if f.pauseErr != nil {
		return nil, f.pauseErr
	}

	f.paused = true

	return connect.NewResponse(&worldv2.PauseResponse{TickHeight: 7}), nil
}

func (f *fakeDebugClient) Resume(
	_ context.Context, _ *connect.Request[worldv2.ResumeRequest],
) (*connect.Response[worldv2.ResumeResponse], error) {
	f.calls = append(f.calls, "resume")
	if f.resumeErr != nil {
		return nil, f.resumeErr
	}

	f.paused = false

	return connect.NewResponse(&worldv2.ResumeResponse{}), nil
}

func (f *fakeDebugClient) Step(
	_ context.Context, req *connect.Request[worldv2.StepRequest],
) (*connect.Response[worldv2.StepResponse], error) {
	f.calls = append(f.calls, "step")
	f.lastStepTicks = req.Msg.GetTicks()

	if len(f.stepErrors) > 0 {
		err := f.stepErrors[0]
		f.stepErrors = f.stepErrors[1:]

		if err != nil {
			return nil, err
		}
	}

	if f.failWhileRunning && !f.paused {
		return nil, connect.NewError(connect.CodeFailedPrecondition, errors.New("world is not paused"))
	}

	return connect.NewResponse(&worldv2.StepResponse{TickHeight: 8}), nil
}

func (f *fakeDebugClient) Reset(
	_ context.Context, _ *connect.Request[worldv2.ResetRequest],
) (*connect.Response[worldv2.ResetResponse], error) {
	f.calls = append(f.calls, "reset")
	if f.resetErr != nil {
		return nil, f.resetErr
	}

	return connect.NewResponse(&worldv2.ResetResponse{}), nil
}

func (f *fakeDebugClient) GetState(
	_ context.Context, _ *connect.Request[worldv2.GetStateRequest],
) (*connect.Response[worldv2.GetStateResponse], error) {
	if f.getStateErr != nil {
		return nil, f.getStateErr
	}

	return connect.NewResponse(&worldv2.GetStateResponse{TickHeight: 7, IsPaused: f.paused}), nil
}

// A running shard is paused and the step retried, and the message says so.
func TestStep_AutoPausesWhenRunning(t *testing.T) {
	t.Parallel()

	fake := &fakeDebugClient{failWhileRunning: true}
	msg, err := Step(t.Context(), fake, "game")

	require.NoError(t, err)
	assert.Equal(t, []string{"step", "pause", "step"}, fake.calls)
	assert.True(t, msg.AutoPaused)
	require.NotNil(t, msg.Tick)
	assert.Equal(t, uint64(8), *msg.Tick)
	assert.Equal(t, `Paused and stepped instance "game" to tick 8`, msg.Message)
}

// An already-paused shard steps directly, with no pause and no retry.
func TestStep_AlreadyPaused_DoesNotPause(t *testing.T) {
	t.Parallel()

	fake := &fakeDebugClient{failWhileRunning: true, paused: true}
	msg, err := Step(t.Context(), fake, "game")

	require.NoError(t, err)
	assert.Equal(t, []string{"step"}, fake.calls)
	assert.Equal(t, `Stepped instance "game" to tick 8`, msg.Message)
}

func TestReset_AutoPausesWhenRunning(t *testing.T) {
	t.Parallel()

	fake := &fakeDebugClient{}
	msg, err := Reset(t.Context(), fake, "game")

	require.NoError(t, err)
	assert.Equal(t, []string{"pause", "reset", "step"}, fake.calls)
	assert.True(t, msg.AutoPaused)
	assert.Equal(t, uint32(resetTicks), fake.lastStepTicks)
	assert.Equal(t, `Paused and reset instance "game"`, msg.Message)
}

func TestReset_AlreadyPaused_DoesNotPause(t *testing.T) {
	t.Parallel()

	fake := &fakeDebugClient{paused: true}
	msg, err := Reset(t.Context(), fake, "game")

	require.NoError(t, err)
	assert.Equal(t, []string{"reset", "step"}, fake.calls)
	assert.False(t, msg.AutoPaused)
	assert.Equal(t, uint32(resetTicks), fake.lastStepTicks)
	assert.Equal(t, `Reset instance "game"`, msg.Message)
}

func TestStep_DoesNotPauseForOtherErrors(t *testing.T) {
	t.Parallel()

	unavailable := connect.NewError(connect.CodeUnavailable, errors.New("unavailable"))
	fake := &fakeDebugClient{stepErrors: []error{unavailable}}

	_, err := Step(t.Context(), fake, "game")

	require.Error(t, err)
	assert.Equal(t, connect.CodeUnavailable, connect.CodeOf(err))
	assert.Equal(t, []string{"step"}, fake.calls)
}

func TestStep_RetryFailureReportsAutoPause(t *testing.T) {
	t.Parallel()

	notPaused := connect.NewError(connect.CodeFailedPrecondition, errors.New("world is not paused"))
	unavailable := connect.NewError(connect.CodeUnavailable, errors.New("unavailable"))
	fake := &fakeDebugClient{stepErrors: []error{notPaused, unavailable}}

	_, err := Step(t.Context(), fake, "game")

	require.Error(t, err)
	assert.Equal(t, connect.CodeUnavailable, connect.CodeOf(err))
	require.ErrorContains(t, err, `instance "game" was paused, but step failed`)
	assert.Equal(t, []string{"step", "pause", "step"}, fake.calls)
}

func TestStep_AutoPauseFailureWrapsError(t *testing.T) {
	t.Parallel()

	fake := &fakeDebugClient{
		failWhileRunning: true,
		pauseErr:         connect.NewError(connect.CodeUnavailable, errors.New("pause refused")),
	}

	res, err := Step(t.Context(), fake, "game")

	require.Error(t, err)
	assert.False(t, res.AutoPaused)
	require.ErrorContains(t, err, `pause instance "game" first`)
	assert.Equal(t, []string{"step", "pause"}, fake.calls)
}

func TestResume_ExplainsNotServed(t *testing.T) {
	t.Parallel()

	fake := &fakeDebugClient{
		resumeErr: connect.NewError(connect.CodeNotFound, errors.New("404 Not Found")),
	}

	_, err := Resume(t.Context(), fake, "game")

	require.Error(t, err)
	assert.Equal(t, connect.CodeNotFound, connect.CodeOf(err))
	require.ErrorContains(t, err, "serves no debug service")
	require.ErrorContains(t, err, "WORLD_DEBUG=true")
}

func TestReset_ErrorPaths(t *testing.T) {
	t.Parallel()

	t.Run("status check not served explains management listener", func(t *testing.T) {
		t.Parallel()

		fake := &fakeDebugClient{
			getStateErr: connect.NewError(connect.CodeNotFound, errors.New("404 Not Found")),
		}

		res, err := Reset(t.Context(), fake, "game")

		require.Error(t, err)
		assert.False(t, res.AutoPaused)
		assert.Equal(t, connect.CodeNotFound, connect.CodeOf(err))
		require.ErrorContains(t, err, "serves no debug service")
		assert.Empty(t, fake.calls)
	})

	t.Run("already paused reset RPC error returns directly", func(t *testing.T) {
		t.Parallel()

		fake := &fakeDebugClient{
			paused:   true,
			resetErr: connect.NewError(connect.CodeInternal, errors.New("reset exploded")),
		}

		res, err := Reset(t.Context(), fake, "game")

		require.Error(t, err)
		assert.False(t, res.AutoPaused)
		assert.Equal(t, connect.CodeInternal, connect.CodeOf(err))
		require.ErrorContains(t, err, "reset exploded")
		assert.NotContains(t, err.Error(), "was paused")
		assert.Equal(t, []string{"reset"}, fake.calls)
	})

	t.Run("step failure after reset reports partial reset", func(t *testing.T) {
		t.Parallel()

		fake := &fakeDebugClient{
			paused:     true,
			stepErrors: []error{connect.NewError(connect.CodeUnavailable, errors.New("step failed"))},
		}

		res, err := Reset(t.Context(), fake, "game")

		require.Error(t, err)
		assert.False(t, res.AutoPaused)
		assert.Equal(t, connect.CodeUnavailable, connect.CodeOf(err))
		require.ErrorContains(t, err, "the reset was requested, but the ticks that carry it out did not run")
		assert.Equal(t, []string{"reset", "step"}, fake.calls)
	})
}
