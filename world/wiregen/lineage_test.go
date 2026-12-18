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
		source = strings.Replace(source, "\tworld.NewCommand[Bank](reg, \"evolve.Bank\")\n\n", "", 1)
		source = strings.Replace(source, "\tworld.NewCommand[Collect](reg, \"evolve.Collect\")\n\n", "", 1)
		source = strings.Replace(source, "\treturn &Game{\n",
			"\tworld.NewCommand["+command+"](reg, \"evolve."+command+"\")\n\n\treturn &Game{\n", 1)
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

	// The two locks merged, histories side by side: world gen refuses to read the result.
	r := bank.Revision()
	merged := collectText +
		"revision " + hex.EncodeToString(r.ID[:]) + " epoch 1 schema " + hex.EncodeToString(r.SchemaHash[:]) + "\n"
	require.NoError(t, os.WriteFile(e.path("world.lock"), []byte(merged), 0o600))

	_, err := e.generate(wiregen.Options{})
	require.ErrorIs(t, err, wire.ErrLockHistory)
	require.ErrorContains(t, err, "world.lock")
}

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

func (r *gitRepo) commit(path string, lock *wire.Lock) {
	r.t.Helper()

	full := filepath.Join(r.dir, path)
	require.NoError(r.t, os.MkdirAll(filepath.Dir(full), 0o750))
	require.NoError(r.t, os.WriteFile(full, lock.Format(), 0o600))
	r.run("add", "-A")
	r.run("commit", "-q", "-m", "lock")
}

func TestReleasedLockReadsGit(t *testing.T) {
	t.Parallel()

	repo := newGitRepo(t)

	first, err := wire.ParseLock("version 3\nepoch 1\n\npublic table shop.Price = 1 {\n  Value fixed = 1\n}\n")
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

	shardDir := filepath.Join(repo.dir, "shard")
	released, _, err = wiregen.ReleasedLock(t.Context(), shardDir, lockPath, "v1:./world.lock")
	require.NoError(t, err)
	assert.Equal(t, first.Revision(), released.Revision())

	released, where, err = wiregen.ReleasedLock(t.Context(), repo.dir, lockPath, "v1:elsewhere/world.lock")
	require.NoError(t, err)
	assert.Nil(t, released)
	assert.Equal(t, "v1:elsewhere/world.lock", where)

	for _, spec := range []string{"v2", "no-such-branch:shard/world.lock", ":shard/world.lock", "--all"} {
		_, _, err = wiregen.ReleasedLock(t.Context(), repo.dir, lockPath, spec)
		require.ErrorIs(t, err, wiregen.ErrRevision, spec)
	}
}

func TestReleasedLockHandlesDashPrefixedRefAndSpacedPath(t *testing.T) {
	t.Parallel()

	repo := newGitRepo(t)

	lock, err := wire.ParseLock("version 3\nepoch 1\n\npublic table shop.Price = 1 {\n  Value fixed = 1\n}\n")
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
