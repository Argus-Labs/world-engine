package wiregen_test

import (
	"encoding/hex"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/world/wire"
	"github.com/argus-labs/world-engine/world/wiregen"
)

// TestGeneratedSiblingsAreToldApart runs the review's sibling scenario (F3) through the
// generator. Two projects start from one generated lock, and each adds a different empty command
// and generates. Both runs succeed with the command at the same type ID and epoch, and nothing
// the locks pin tells them apart. The lineage check against the released parent passes each, the
// check of one against the other refuses it, and a lock with both histories is not read at all.
func TestGeneratedSiblingsAreToldApart(t *testing.T) {
	t.Parallel()

	e := newEvolving(t)
	parent := e.write(wiregen.Options{}).Lock
	parentText := e.read("world.lock")

	sibling := func(command string) (*wire.Lock, string) {
		t.Helper()

		require.NoError(t, os.WriteFile(e.path("world.lock"), []byte(parentText), 0o600))
		require.NoError(t, os.WriteFile(e.path("command.go"), []byte("package evolve\n\n"+
			"// "+command+" is a command one sibling adds.\ntype "+command+" struct{}\n"), 0o600))

		source := e.read("evolve.go")
		source = strings.Replace(source, "\t\tworld.Command[Bank](),\n", "", 1)
		source = strings.Replace(source, "\t\tworld.Command[Collect](),\n", "", 1)
		source = strings.Replace(source, "\t\tworld.Component[Legacy](world.Public),\n",
			"\t\tworld.Component[Legacy](world.Public),\n\t\tworld.Command["+command+"](),\n", 1)
		require.NoError(t, os.WriteFile(e.path("evolve.go"), []byte(source), 0o600))

		result := e.write(wiregen.Options{})
		require.False(t, wire.Breaking(result.Findings))

		return result.Lock, e.read("world.lock")
	}

	bank, _ := sibling("Bank")
	collect, collectText := sibling("Collect")

	b, ok := bank.Type("evolve.Bank")
	require.True(t, ok)

	c, ok := collect.Type("evolve.Collect")
	require.True(t, ok)
	require.Equal(t, b.ID, c.ID)
	require.Equal(t, bank.Epoch, collect.Epoch)
	require.NotEqual(t, bank.Hash(), collect.Hash())
	assert.NotEqual(t, bank.Revision(), collect.Revision())

	require.NoError(t, bank.CheckLineage(parent))
	require.NoError(t, collect.CheckLineage(parent))
	require.ErrorIs(t, bank.CheckLineage(collect), wire.ErrLineage)
	require.ErrorIs(t, collect.CheckLineage(bank), wire.ErrLineage)

	// The two locks merged, histories side by side: `world gen` and `world gen --check` refuse to
	// read the result.
	r := bank.Revision()
	merged := collectText +
		"revision " + hex.EncodeToString(r.ID[:]) + " epoch 1 schema " + hex.EncodeToString(r.SchemaHash[:]) + "\n"
	require.NoError(t, os.WriteFile(e.path("world.lock"), []byte(merged), 0o600))

	_, err := e.generate(wiregen.Options{})
	require.ErrorIs(t, err, wire.ErrLockHistory)
	require.ErrorContains(t, err, "world.lock")
}

// gitRepo is a repository of its own in a temporary directory, which ignores the user's git
// configuration.
type gitRepo struct {
	t   *testing.T
	dir string
}

func newGitRepo(t *testing.T) *gitRepo {
	t.Helper()

	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}

	r := &gitRepo{t: t, dir: t.TempDir()}
	r.run("init", "-q", "-b", "main")

	return r
}

func (r *gitRepo) run(args ...string) {
	r.t.Helper()

	cmd := exec.CommandContext(r.t.Context(), "git", args...)
	cmd.Dir = r.dir

	// Nothing from a git that runs the tests, such as a hook's GIT_DIR, may point elsewhere.
	env := slices.DeleteFunc(os.Environ(), func(kv string) bool { return strings.HasPrefix(kv, "GIT_") })
	env = append(env,
		"GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_CONFIG_NOSYSTEM=1",
		"GIT_AUTHOR_NAME=test", "GIT_AUTHOR_EMAIL=test@example.com",
		"GIT_COMMITTER_NAME=test", "GIT_COMMITTER_EMAIL=test@example.com",
	)
	cmd.Env = env

	out, err := cmd.CombinedOutput()
	require.NoError(r.t, err, "git %v: %s", args, out)
}

// commit writes a lock to path, relative to the repository, and commits it.
func (r *gitRepo) commit(path string, lock *wire.Lock) {
	r.t.Helper()

	full := filepath.Join(r.dir, path)
	require.NoError(r.t, os.MkdirAll(filepath.Dir(full), 0o750))
	require.NoError(r.t, os.WriteFile(full, lock.Format(), 0o600))
	r.run("add", "-A")
	r.run("commit", "-q", "-m", "lock")
}

// TestReleasedLockReadsGit: a released lock is named by a git revision, for the lock at the same
// path, or by REV:PATH. A revision without the lock is reported as nothing released, and one git
// does not know is an error rather than a release with no lock.
func TestReleasedLockReadsGit(t *testing.T) {
	t.Parallel()

	repo := newGitRepo(t)

	first, err := wire.ParseLock("version 1\nepoch 1\n\npublic component shop.Price = 1 {\n  Value fixed = 1\n}\n")
	require.NoError(t, err)

	schema := first.Schema()
	schema.Types = append(slices.Clone(schema.Types), wire.Type{Name: "shop.Sale", Kind: wire.KindEvent})
	second, _ := first.Update(schema)

	repo.commit("shard/world.lock", first)
	repo.run("tag", "v1")
	repo.commit("shard/world.lock", second)

	lockPath := filepath.Join(repo.dir, "shard", "world.lock")

	released, where, err := wiregen.ReleasedLock(t.Context(), "", lockPath, "v1")
	require.NoError(t, err)
	assert.Equal(t, "v1:shard/world.lock", where)
	assert.Equal(t, first.Revision(), released.Revision())
	require.NoError(t, second.CheckLineage(released))

	released, _, err = wiregen.ReleasedLock(t.Context(), repo.dir, lockPath, "main:shard/world.lock")
	require.NoError(t, err)
	assert.Equal(t, second.Revision(), released.Revision())

	// Relative to dir.
	shardDir := filepath.Join(repo.dir, "shard")
	released, _, err = wiregen.ReleasedLock(t.Context(), shardDir, lockPath, "v1:./world.lock")
	require.NoError(t, err)
	assert.Equal(t, first.Revision(), released.Revision())

	// Nothing at that path in that revision.
	released, where, err = wiregen.ReleasedLock(t.Context(), repo.dir, lockPath, "v1:elsewhere/world.lock")
	require.NoError(t, err)
	assert.Nil(t, released)
	assert.Equal(t, "v1:elsewhere/world.lock", where)

	// Not a revision.
	for _, spec := range []string{"v2", "no-such-branch:shard/world.lock", ":shard/world.lock", "--all"} {
		_, _, err = wiregen.ReleasedLock(t.Context(), repo.dir, lockPath, spec)
		require.ErrorIs(t, err, wiregen.ErrRevision, spec)
	}
}

// TestReleasedLockHandlesDashPrefixedRefAndSpacedPath exercises git cat-file --end-of-options
// with a dash-prefixed ref so it cannot be interpreted as a git option, and verifies leading
// whitespace in a repository subdirectory path is preserved.
func TestReleasedLockHandlesDashPrefixedRefAndSpacedPath(t *testing.T) {
	t.Parallel()

	repo := newGitRepo(t)

	lock, err := wire.ParseLock("version 1\nepoch 1\n\npublic component shop.Price = 1 {\n  Value fixed = 1\n}\n")
	require.NoError(t, err)

	repo.commit("shard/world.lock", lock)
	repo.commit(" spaced/world.lock", lock)
	repo.run("update-ref", "refs/tags/-p", "HEAD")
	repo.run("tag", "v1")

	lockPath := filepath.Join(repo.dir, "shard", "world.lock")

	released, where, err := wiregen.ReleasedLock(t.Context(), "", lockPath, "-p")
	require.NoError(t, err)
	require.NotNil(t, released)
	assert.Equal(t, "-p:shard/world.lock", where)
	assert.Equal(t, lock.Revision(), released.Revision())

	released, where, err = wiregen.ReleasedLock(t.Context(), repo.dir, lockPath, "-p:shard/world.lock")
	require.NoError(t, err)
	require.NotNil(t, released)
	assert.Equal(t, "-p:shard/world.lock", where)
	assert.Equal(t, lock.Revision(), released.Revision())

	spacedLockPath := filepath.Join(repo.dir, " spaced", "world.lock")

	released, where, err = wiregen.ReleasedLock(t.Context(), "", spacedLockPath, "v1")
	require.NoError(t, err)
	require.NotNil(t, released)
	assert.Equal(t, "v1: spaced/world.lock", where)
	assert.Equal(t, lock.Revision(), released.Revision())
}
