package gen

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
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
	combatPkg  = "../../../internal/testgame/combat"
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

// TestReleasedChecksTheLineage: --released reads a lock from a git revision and requires the
// shard's lock to descend from it. A sibling of it is refused; a revision without the lock is
// skipped with a warning; a name git does not know as a commit is an error, never a release with
// nothing in it.
func TestReleasedChecksTheLineage(t *testing.T) {
	t.Parallel()

	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}

	dir := t.TempDir()
	git := func(args ...string) {
		t.Helper()

		cmd := exec.CommandContext(t.Context(), "git", args...)
		cmd.Dir = dir

		env := slices.DeleteFunc(os.Environ(), func(kv string) bool { return strings.HasPrefix(kv, "GIT_") })
		env = append(env, "GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_CONFIG_NOSYSTEM=1",
			"GIT_AUTHOR_NAME=test", "GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=test", "GIT_COMMITTER_EMAIL=test@example.com")
		cmd.Env = env

		out, err := cmd.CombinedOutput()
		require.NoError(t, err, "git %v: %s", args, out)
	}

	parent, err := wire.ParseLock("version 1\nepoch 1\n\npublic component game.Score = 1 {\n  Points uint32 = 1\n}\n")
	require.NoError(t, err)

	grown := func(command string) *wire.Lock {
		schema := parent.Schema()
		schema.Types = append(slices.Clone(schema.Types), wire.Type{Name: command, Kind: wire.KindCommand})
		lock, _ := parent.Update(schema)

		return lock
	}
	bank, collect := grown("game.Bank"), grown("game.Collect")

	lockPath := filepath.Join(dir, "game", wire.LockFileName)
	require.NoError(t, os.MkdirAll(filepath.Dir(lockPath), 0o750))
	git("init", "-q", "-b", "main")
	git("commit", "-q", "--allow-empty", "-m", "before the lock")
	git("tag", "empty")

	for _, step := range []struct {
		lock *wire.Lock
		tag  string
	}{{parent, "v1"}, {bank, "bank"}} {
		require.NoError(t, os.WriteFile(lockPath, step.lock.Format(), 0o600))
		git("add", "-A")
		git("commit", "-q", "-m", step.tag)
		git("tag", step.tag)
	}

	check := func(lock *wire.Lock, released ...string) error {
		return (&Cmd{Released: released}).checkReleased(&wiregen.Result{Lock: lock, LockPath: lockPath})
	}

	require.NoError(t, check(collect, "v1"))
	require.NoError(t, check(bank, "v1", "bank"))
	require.NoError(t, check(collect, "empty"), "nothing released there")

	err = check(collect, "v1", "bank")
	require.ErrorIs(t, err, wire.ErrLineage)
	assert.ErrorContains(t, err, "--released bank:game/world.lock")

	err = check(collect, "no-such-revision")
	require.ErrorIs(t, err, wiregen.ErrRevision)
	assert.ErrorContains(t, err, "--released no-such-revision")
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

// TestRunRefusesALockPassedUnderItsOldName: --lock naming a cardinal.lock is refused in a check as
// in a run, before the lock is read.
func TestRunRefusesALockPassedUnderItsOldName(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	old := filepath.Join(dir, "cardinal.lock")
	require.NoError(t, os.WriteFile(old, []byte("epoch 1\n"), 0o600))

	for _, check := range []bool{true, false} {
		err := (&Cmd{Packages: []string{kitchenPkg, pantryPkg}, Lock: old, Check: check}).Run()
		require.ErrorIs(t, err, wiregen.ErrOldLock)
		require.ErrorContains(t, err, "git mv cardinal.lock world.lock")
	}
}
