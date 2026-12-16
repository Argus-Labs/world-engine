package root

import (
	"bytes"
	"context"
	"os/exec"
	"testing"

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
