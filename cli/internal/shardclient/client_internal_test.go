package shardclient

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	worldv3 "github.com/argus-labs/world-engine/proto/gen/go/worldengine/world/v3"
)

// TestAwait_CanceledWithEndedSessionReturnsCanceled deterministically exercises
// both select branches of await (ctx.Done and sess.ended) when caller cancellation
// races stream teardown, ensuring sessionEndedError never misreports ErrNoReply.
func TestAwait_CanceledWithEndedSessionReturnsCanceled(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	streamErr := errors.New("stream canceled by transport")

	// Direct check on sessionEndedError guarantees 100% deterministic coverage.
	err := sessionEndedError(ctx, streamErr)
	require.ErrorIs(t, err, context.Canceled)
	require.NotErrorIs(t, err, ErrNoReply)

	// Exercise await repeatedly with both ctx.Done and sess.ended ready so both
	// select cases are hit.
	c := New("", Management{})
	ended := make(chan struct{})
	close(ended)

	sess := &session{
		messages: make(chan *worldv3.ServerMessage),
		ended:    ended,
		err:      streamErr,
	}

	for range 50 {
		_, awaitErr := c.await(ctx, sess, 1)
		require.ErrorIs(t, awaitErr, context.Canceled)
		require.NotErrorIs(t, awaitErr, ErrNoReply)
	}
}

// TestAwait_DeadlineExceededWrapsMessage verifies both ctx.Done and sess.ended
// paths wrap [context.DeadlineExceeded] with a clear timeout message.
func TestAwait_DeadlineExceededWrapsMessage(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
	t.Cleanup(cancel)

	c := New("", Management{})

	t.Run("ctx.Done path", func(t *testing.T) {
		t.Parallel()

		sess := &session{
			messages: make(chan *worldv3.ServerMessage),
			ended:    make(chan struct{}),
		}

		_, err := c.await(ctx, sess, 1)
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.NotErrorIs(t, err, ErrNoReply)
		assert.Contains(t, err.Error(), "timed out waiting for shard reply")
	})

	t.Run("sess.ended path", func(t *testing.T) {
		t.Parallel()

		err := sessionEndedError(ctx, errors.New("stream closed"))
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.NotErrorIs(t, err, ErrNoReply)
		assert.Contains(t, err.Error(), "timed out waiting for shard reply")
	})
}
