package gen

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/world/wire"
	"github.com/argus-labs/world-engine/world/wiregen"

	"github.com/argus-labs/world-engine/cli/internal/generate"
)

// The packages the tests run the command on, relative to this directory.
const (
	kitchenPkg     = "../../../world/wiregen/testdata/kitchen"
	pantryPkg      = kitchenPkg + "/pantry"
	physicsGamePkg = "../../../world/wiregen/testdata/physicsgame"
	// stalePkg has generated code that is out of date and no lock, and stays that way.
	stalePkg = "../../../world/wiregen/testdata/stale"
)

// TestCheckPassesOnCheckedInOutputs: `world gen --check` succeeds on the packages whose generated
// files are checked in.
func TestCheckPassesOnCheckedInOutputs(t *testing.T) {
	t.Parallel()

	for name, packages := range map[string][]string{
		"physicsgame": {physicsGamePkg},
		"kitchen":     {kitchenPkg, pantryPkg},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			require.NoError(t, (&Cmd{Packages: packages, Check: true}).Run(t.Context()))
		})
	}
}

// TestCheckFailsOnDrift: `world gen --check` fails, and writes nothing, when the generated files
// are not what the generator would write.
func TestCheckFailsOnDrift(t *testing.T) {
	t.Parallel()

	err := (&Cmd{Packages: []string{stalePkg}, Check: true}).Run(t.Context())
	require.ErrorIs(t, err, generate.ErrDrift)

	// Still out of date: the check wrote nothing.
	err = (&Cmd{Packages: []string{stalePkg}, Check: true}).Run(t.Context())
	require.ErrorIs(t, err, generate.ErrDrift)
}

func TestRunRefusesBadInput(t *testing.T) {
	t.Parallel()

	require.Error(
		t,
		(&Cmd{Packages: []string{physicsGamePkg}, Check: true, Rename: []string{"nonsense"}}).Run(t.Context()),
	)

	// A rename note that names nothing in the lock is an error, not a silent no-op.
	err := (&Cmd{
		Packages: []string{physicsGamePkg}, Check: true, Rename: []string{"physicsgame.Nope=physicsgame.Other"},
	}).Run(t.Context())
	require.Error(t, err)
	require.NotErrorIs(t, err, generate.ErrDrift)
	assert.ErrorContains(t, err, "physicsgame.Nope")
}

// TestRunRefusesTheOldLockName: where a cardinal.lock sits and no world.lock, `world gen` refuses
// and says how to move the lock, rather than start a new one that renumbers every type.
func TestRunRefusesTheOldLockName(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "cardinal.lock"), []byte("epoch 1\n"), 0o600))

	err := (&Cmd{Packages: []string{kitchenPkg, pantryPkg}, Lock: filepath.Join(dir, wire.LockFileName), Check: true}).Run(
		t.Context(),
	)
	require.ErrorIs(t, err, wiregen.ErrOldLock)
	require.ErrorContains(t, err, "git mv cardinal.lock world.lock")
}

// TestRunRefusesALockPassedUnderItsOldName: --lock naming a cardinal.lock is refused in a check as
// in a run, before the lock is read.
func TestRunRefusesALockPassedUnderItsOldName(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	old := filepath.Join(dir, "cardinal.lock")
	require.NoError(t, os.WriteFile(old, []byte("epoch 1\n"), 0o600))

	for _, check := range []bool{true, false} {
		err := (&Cmd{Packages: []string{kitchenPkg, pantryPkg}, Lock: old, Check: check}).Run(t.Context())
		require.ErrorIs(t, err, wiregen.ErrOldLock)
		require.ErrorContains(t, err, "git mv cardinal.lock world.lock")
	}
}
