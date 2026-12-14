package clierr_test

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/rotisserie/eris"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/cli/internal/clierr"
)

func TestShouldPrint_Silent(t *testing.T) {
	t.Parallel()

	s := clierr.NewSilent(errors.New("user cancelled"))
	require.Error(t, s)
	assert.True(t, clierr.IsSilent(s))
	assert.False(t, clierr.ShouldPrint(s))
}

func TestShouldPrint_NonSilent(t *testing.T) {
	t.Parallel()

	err := eris.New("visible error")
	assert.True(t, clierr.ShouldPrint(err))
}

func TestShouldPrint_CancelSuppressed(t *testing.T) {
	t.Parallel()

	canceled := eris.Wrap(context.Canceled, `list containers for project "demo"`)

	cases := []struct {
		name string
		err  error
	}{
		{"bare", context.Canceled},
		{"eris-wrapped", canceled},
		{"inside kong join", errors.Join(canceled, nil)},
		{"silent wrapping cancel", clierr.NewSilent(context.Canceled)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			assert.False(t, clierr.ShouldPrint(tc.err))
		})
	}
}

// A SilentError inside kong's [errors.Join] stays non-printable: kong wraps every
// command error this way, which eris.As can't see into.
func TestShouldPrint_SilentInsideKongJoin(t *testing.T) {
	t.Parallel()

	s := eris.Wrap(clierr.NewSilent(errors.New("user cancelled")), "cluster start")
	assert.False(t, clierr.ShouldPrint(errors.Join(s, nil)))
}

func TestInterruptDoesNotHideShutdownFailure(t *testing.T) {
	t.Parallel()

	cancel := eris.Wrap(context.Canceled, "stop requested")
	assert.Equal(t, clierr.ExitInterrupted, clierr.ExitCode(errors.Join(cancel, nil)))
	assert.Equal(t, clierr.ExitInterrupted, clierr.ExitCode(clierr.NewSilent(cancel)))

	failed := errors.New("stop failed")
	for _, err := range []error{
		clierr.JoinFailures(cancel, failed),
		errors.Join(failed, cancel),
		eris.Wrap(errors.Join(clierr.NewSilent(cancel), failed), "shutdown"),
		clierr.JoinFailures(errors.Join(failed, cancel), clierr.NewSilent(cancel)),
	} {
		require.ErrorIs(t, err, failed)
		assert.True(t, clierr.ShouldPrint(err))
		assert.Equal(t, clierr.ExitFailed, clierr.ExitCode(err))
	}

	assert.False(t, clierr.ShouldPrint(clierr.NewSilent(errors.Join(failed, cancel))))
}

func TestJoinFailures(t *testing.T) {
	t.Parallel()

	real1 := eris.New("cluster failed")
	real2 := eris.New("build failed")
	silent := clierr.NewSilent(errors.New("canceled"))

	require.NoError(t, clierr.JoinFailures(nil, nil))
	assert.Same(t, silent, clierr.JoinFailures(nil, silent), "only a cancel: stay silent")

	got := clierr.JoinFailures(real1, silent)
	assert.True(t, clierr.ShouldPrint(got), "a cancel must not hide a real failure")
	require.ErrorIs(t, got, real1)

	got = clierr.JoinFailures(real1, real2)
	require.ErrorIs(t, got, real1)
	require.ErrorIs(t, got, real2)

	// Regression: shard A failed, then Ctrl+C hit shard B. The join read as
	// canceled, so A's error was never printed.
	canceled := fmt.Errorf("redeploy shard b: %w", context.Canceled)
	got = clierr.JoinFailures(real1, canceled)
	require.ErrorIs(t, got, real1)
	require.NotErrorIs(t, got, context.Canceled)
	assert.True(t, clierr.ShouldPrint(got), "a real failure must still print")
	assert.Same(t, canceled, clierr.JoinFailures(nil, canceled), "only a cancel: stay a cancel")
}
