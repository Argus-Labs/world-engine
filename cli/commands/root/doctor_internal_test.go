package root

import (
	"bytes"
	"context"
	"encoding/json"
	"os/exec"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/cli/internal/clierr"
	"github.com/argus-labs/world-engine/cli/internal/dependency"
)

func TestRunDoctor_CanceledExitsInterruptedWithoutOutput(t *testing.T) {
	t.Parallel()

	for _, jsonOut := range []bool{false, true} {
		name := "text"
		if jsonOut {
			name = "json"
		}

		t.Run(name, func(t *testing.T) {
			t.Parallel()

			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()

			deps := []dependency.Dependency{
				{
					Name: "MissingTool",
					Help: "install it",
					CmdFactory: func(c context.Context) *exec.Cmd {
						return exec.CommandContext(c, "false")
					},
				},
				{
					Name: "InterruptedTool",
					Help: "should not print",
					CmdFactory: func(c context.Context) *exec.Cmd {
						cancel()
						return exec.CommandContext(c, "sleep", "10")
					},
				},
			}

			var out bytes.Buffer

			err := runDoctor(ctx, &out, jsonOut, deps...)
			require.ErrorIs(t, err, context.Canceled)
			assert.Equal(t, clierr.ExitInterrupted, clierr.ExitCode(err))
			assert.False(t, clierr.ShouldPrint(err))
			assert.Empty(t, out.String())
		})
	}
}

func TestRunDoctor_MissingDependencyPrintsAndExitsFailed(t *testing.T) {
	t.Parallel()

	deps := []dependency.Dependency{
		{
			Name: "Present",
			CmdFactory: func(c context.Context) *exec.Cmd {
				return exec.CommandContext(c, "true")
			},
		},
		{
			Name: "Missing",
			Help: "install missing",
			CmdFactory: func(c context.Context) *exec.Cmd {
				return exec.CommandContext(c, "false")
			},
		},
	}

	var out bytes.Buffer

	err := runDoctor(t.Context(), &out, false, deps...)
	require.Error(t, err)
	assert.True(t, clierr.IsSilent(err))
	assert.Equal(t, clierr.ExitFailed, clierr.ExitCode(err))
	assert.Contains(t, out.String(), "ok   Present")
	assert.Contains(t, out.String(), "fail Missing")
	assert.Contains(t, out.String(), "install missing")
}

func TestRunDoctor_TimedOutDependencyReportsTimeoutInsteadOfInstallHelp(t *testing.T) {
	t.Parallel()

	slowGo := dependency.Dependency{
		Name:    "Go",
		Help:    "Go is required... install Go",
		Timeout: 50 * time.Millisecond,
		CmdFactory: func(c context.Context) *exec.Cmd {
			return exec.CommandContext(c, "sleep", "10")
		},
	}

	t.Run("text", func(t *testing.T) {
		t.Parallel()

		var out bytes.Buffer

		err := runDoctor(t.Context(), &out, false, slowGo)
		require.ErrorIs(t, err, context.DeadlineExceeded)
		assert.True(t, clierr.IsSilent(err))
		assert.Equal(t, clierr.ExitFailed, clierr.ExitCode(err))
		assert.Contains(t, out.String(), "fail Go")
		assert.Contains(t, out.String(), "timed out")
		assert.NotContains(t, out.String(), "install Go")
	})

	t.Run("json", func(t *testing.T) {
		t.Parallel()

		var out bytes.Buffer

		err := runDoctor(t.Context(), &out, true, slowGo)
		require.ErrorIs(t, err, context.DeadlineExceeded)

		var got []dependencyResult
		require.NoError(t, json.Unmarshal(out.Bytes(), &got))
		require.Len(t, got, 1)
		assert.Equal(t, "Go", got[0].Name)
		assert.False(t, got[0].OK)
		assert.True(t, got[0].TimedOut)
		assert.Contains(t, got[0].Hint, "timed out")
		assert.NotContains(t, got[0].Hint, "install Go")
	})
}
