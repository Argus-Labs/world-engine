package gen

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/pkg/world/wire"
	"github.com/argus-labs/world-engine/pkg/world/wire/wiregen"
)

// The packages the tests run the command on, relative to this directory.
const (
	kitchenPkg = "../../../pkg/world/wire/internal/kitchen"
	pantryPkg  = kitchenPkg + "/pantry"
	combatPkg  = "../../../pkg/examples/rampage/combat"
	// stalePkg has generated code that is out of date and no lock, and stays that way.
	stalePkg = "../../../pkg/world/wire/wiregen/testdata/stale"
)

func TestParseRenames(t *testing.T) {
	t.Parallel()

	renames, err := parseRenames([]string{"combat.Health.HP=Current", " combat.Health = combat.Vitals "})
	require.NoError(t, err)
	assert.Equal(t, []wire.Rename{
		{From: "combat.Health.HP", To: "Current"},
		{From: "combat.Health", To: "combat.Vitals"},
	}, renames)

	for _, bad := range []string{"combat.Health.HP", "=Current", "combat.Health.HP=", ""} {
		_, err := parseRenames([]string{bad})
		require.Error(t, err, bad)
	}
}

// TestCheckPassesOnCheckedInOutputs: `world gen --check` succeeds on the packages whose generated
// files are checked in.
func TestCheckPassesOnCheckedInOutputs(t *testing.T) {
	t.Parallel()

	for name, packages := range map[string][]string{
		"combat":  {combatPkg},
		"kitchen": {kitchenPkg, pantryPkg},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			require.NoError(t, (&Cmd{Packages: packages, Check: true}).Run())
		})
	}
}

// TestCheckFailsOnDrift: `world gen --check` fails, and writes nothing, when the generated files
// are not what the generator would write.
func TestCheckFailsOnDrift(t *testing.T) {
	t.Parallel()

	err := (&Cmd{Packages: []string{stalePkg}, Check: true}).Run()
	require.ErrorIs(t, err, ErrDrift)

	// Still out of date: the check wrote nothing.
	err = (&Cmd{Packages: []string{stalePkg}, Check: true}).Run()
	require.ErrorIs(t, err, ErrDrift)
}

func TestRunRefusesBadInput(t *testing.T) {
	t.Parallel()

	require.Error(t, (&Cmd{Packages: []string{combatPkg}, Check: true, Rename: []string{"nonsense"}}).Run())

	// A rename note that names nothing in the lock is an error, not a silent no-op.
	err := (&Cmd{Packages: []string{combatPkg}, Check: true, Rename: []string{"combat.Nope=combat.Other"}}).Run()
	require.Error(t, err)
	require.NotErrorIs(t, err, ErrDrift)
	assert.ErrorContains(t, err, "combat.Nope")
}

// TestRunRefusesTheOldLockName: where a cardinal.lock sits and no world.lock, `world gen` refuses
// and says how to move the lock, rather than start a new one that renumbers every type.
func TestRunRefusesTheOldLockName(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "cardinal.lock"), []byte("epoch 1\n"), 0o600))

	err := (&Cmd{Packages: []string{kitchenPkg, pantryPkg}, Lock: filepath.Join(dir, wire.LockFileName), Check: true}).Run()
	require.ErrorIs(t, err, wiregen.ErrOldLock)
	require.ErrorContains(t, err, "git mv cardinal.lock world.lock")
}
