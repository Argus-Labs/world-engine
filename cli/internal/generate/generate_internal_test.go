package generate

import (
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
		return (Options{Dir: dir, Released: released}).checkReleased(
			t.Context(),
			&wiregen.Result{Lock: lock, LockPath: lockPath},
			&Report{},
		)
	}

	require.NoError(t, check(collect, "v1"))
	require.NoError(t, check(bank, "v1", "bank"))
	require.NoError(t, check(collect, "empty"), "nothing released there")
	require.ErrorContains(t, check(collect, "v1:wrong/world.lock"), "no lock at the specified path")
	require.NoError(t, check(collect, "v1:game/world.lock"))

	err = check(collect, "v1", "bank")
	require.ErrorIs(t, err, wire.ErrLineage)
	require.ErrorContains(t, err, "--released bank:game/world.lock")

	err = check(collect, "no-such-revision")
	require.ErrorIs(t, err, wiregen.ErrRevision)
	require.ErrorContains(t, err, "--released no-such-revision")
}

func TestCSharpProjectProfiles(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()

	const settings = `organization = "studio"
project = "arena"
[auth]
mode = "argus"
url = "https://login.example/"
[[shards]]
id = "east"
path = "servers/match"
pool_size = 2
[[shards]]
id = "chat"
`
	require.NoError(t, os.WriteFile(filepath.Join(dir, "world.toml"), []byte(settings), 0o600))

	opts, err := loadProject(Options{Dir: dir, CSharp: t.TempDir()})
	require.NoError(t, err)
	groups, err := opts.groups()
	require.NoError(t, err)
	require.Len(t, groups, 2)

	for path, id := range map[string]string{"servers/match/play": "east", "shards/chat/chat": "chat"} {
		profile := opts.clientOptions(filepath.Join(dir, path, "world.lock"))
		assert.Equal(t, "studio/arena", profile.GameID)
		assert.Equal(t, "https://login.example", profile.AuthURL)
		assert.Equal(t, id, profile.ShardID)
	}

	external := opts.clientOptions(filepath.Join(dir, "servers/matchmaking/world.lock"))
	assert.Empty(t, external.GameID)
	assert.Empty(t, external.AuthURL)
}

func TestClientDefaults(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c, err := loadProject(Options{Dir: dir})
	require.NoError(t, err)
	assert.Empty(t, c.TypeScript)
	assert.Empty(t, c.CSharp)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "world.toml"), []byte(`organization = "studio"
project = "arena"
[clients]
typescript = "../web"
csharp = "Assets/Game"
[[shards]]
id = "game"
`), 0o600))
	c, err = loadProject(Options{Dir: dir})
	require.NoError(t, err)
	assert.Equal(t, filepath.Join(dir, "../web"), c.TypeScript)
	assert.Equal(t, filepath.Join(dir, "Assets/Game"), c.CSharp)
	override, err := loadProject(Options{Dir: dir, CSharp: "out.cs"})
	require.NoError(t, err)
	assert.Equal(t, "out.cs", override.CSharp)
	assert.Equal(t, c.TypeScript, override.TypeScript)
}

func TestFormatBreakingErrorLeadsWithFindingsInCheckMode(t *testing.T) {
	t.Parallel()

	findings := []wire.Finding{{Change: wire.FieldRemoved, Type: "game.Health", Field: "HP", Breaking: true}}

	err := formatBreakingError(findings, wiregen.ErrBreaking, true)
	require.ErrorIs(t, err, wiregen.ErrBreaking)
	require.ErrorIs(t, err, ErrDrift)
	assert.True(t, strings.HasPrefix(err.Error(), findings[0].String()),
		"check mode must lead with breaking findings, got: %q", err.Error())
	assert.False(t, strings.HasPrefix(err.Error(), ErrDrift.Error()),
		"check mode must not lead with 'run world gen' for breaking changes: %q", err.Error())

	writeErr := formatBreakingError(findings, wiregen.ErrBreaking, false)
	require.ErrorIs(t, writeErr, wiregen.ErrBreaking)
	require.NotErrorIs(t, writeErr, ErrDrift)
	assert.Contains(t, writeErr.Error(), "--allow-breaking")
}
