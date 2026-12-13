package errors_test

import (
	"errors"
	"testing"

	"github.com/rotisserie/eris"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	pkgerrors "github.com/argus-labs/world-engine/cli/internal/errors"
)

func TestExitCode(t *testing.T) {
	t.Parallel()

	plain := eris.New("it broke")

	assert.Zero(t, pkgerrors.ExitCode(nil))
	assert.Equal(t, pkgerrors.ExitFailed, pkgerrors.ExitCode(plain))
	require.NoError(t, pkgerrors.WithExitCode(nil, pkgerrors.ExitUsage))

	usage := pkgerrors.WithExitCode(plain, pkgerrors.ExitUsage)
	require.ErrorIs(t, usage, plain)
	assert.Equal(t, "it broke", usage.Error())
	assert.Equal(t, pkgerrors.ExitUsage, pkgerrors.ExitCode(usage))
	assert.True(t, pkgerrors.ShouldPrint(usage))

	// As kong hands a command's error to main: joined, and wrapped on the way.
	assert.Equal(t, pkgerrors.ExitUsage, pkgerrors.ExitCode(errors.Join(eris.Wrap(usage, "world vet"), nil)))

	// A status and silence combine: the command has printed its answer already.
	quiet := pkgerrors.WithExitCode(pkgerrors.NewSilent(plain), pkgerrors.ExitFailed)
	assert.False(t, pkgerrors.ShouldPrint(quiet))
	assert.Equal(t, pkgerrors.ExitFailed, pkgerrors.ExitCode(quiet))
}
