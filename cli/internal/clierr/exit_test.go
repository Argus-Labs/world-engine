package clierr_test

import (
	"errors"
	"testing"

	"github.com/rotisserie/eris"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/cli/internal/clierr"
)

func TestExitCode(t *testing.T) {
	t.Parallel()

	plain := eris.New("it broke")

	assert.Zero(t, clierr.ExitCode(nil))
	assert.Equal(t, clierr.ExitFailed, clierr.ExitCode(plain))
	require.NoError(t, clierr.WithExitCode(nil, clierr.ExitUsage))

	usage := clierr.WithExitCode(plain, clierr.ExitUsage)
	require.ErrorIs(t, usage, plain)
	assert.Equal(t, "it broke", usage.Error())
	assert.Equal(t, clierr.ExitUsage, clierr.ExitCode(usage))
	assert.True(t, clierr.ShouldPrint(usage))

	// As kong hands a command's error to main: joined, and wrapped on the way.
	assert.Equal(t, clierr.ExitUsage, clierr.ExitCode(errors.Join(eris.Wrap(usage, "world vet"), nil)))

	// A status and silence combine: the command has printed its answer already.
	quiet := clierr.WithExitCode(clierr.NewSilent(plain), clierr.ExitFailed)
	assert.False(t, clierr.ShouldPrint(quiet))
	assert.Equal(t, clierr.ExitFailed, clierr.ExitCode(quiet))
}
