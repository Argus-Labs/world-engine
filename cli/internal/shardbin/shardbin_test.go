package shardbin_test

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/cli/internal/shardbin"
	"github.com/argus-labs/world-engine/cli/internal/worldtoml"
)

// project writes a project directory with the given world.toml and returns it.
func project(t *testing.T, worldTOML string) string {
	t.Helper()

	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "world.toml"), []byte(worldTOML), 0o600))

	return dir
}

const (
	oneShard = `organization = "org"
project = "proj"

[[shards]]
id = "game"
`
	twoShards = `organization = "org"
project = "proj"

[[shards]]
id = "game"
tick_rate = 30

[[shards]]
id = "lobby"
path = "./services/lobby/"
pool_size = 2
`
)

// The tests that resolve are not parallel: Resolve reads the process's environment, which some of
// them set.

func TestResolve(t *testing.T) {
	tests := []struct {
		name      string
		worldTOML string
		shard     string
		want      shardbin.Target
	}{
		{
			name:      "the only shard, by default, under the names world start serves it with",
			worldTOML: oneShard,
			want: shardbin.Target{
				Package:  "./shards/game",
				Env:      []string{"WORLD_PROJECT=proj", "WORLD_SHARD_ID=game"},
				Project:  "proj",
				Instance: "game",
			},
		},
		{
			name:      "a shard by its ID, with the tick rate world.toml gives it",
			worldTOML: twoShards,
			shard:     "game",
			want: shardbin.Target{
				Package:  "./shards/game",
				Env:      []string{"WORLD_PROJECT=proj", "WORLD_SHARD_ID=game", "WORLD_TICK_RATE=30"},
				Project:  "proj",
				Instance: "game",
			},
		},
		{
			name:      "a shard with a path of its own, and a pool: its first instance",
			worldTOML: twoShards,
			shard:     "lobby",
			want: shardbin.Target{
				Package:  "./services/lobby",
				Env:      []string{"WORLD_PROJECT=proj", "WORLD_SHARD_ID=lobby"},
				Project:  "proj",
				Instance: "lobby",
			},
		},
		{
			name:      "another instance of a pool, by its instance ID",
			worldTOML: twoShards,
			shard:     "lobby-2",
			want: shardbin.Target{
				Package:  "./services/lobby",
				Env:      []string{"WORLD_PROJECT=proj", "WORLD_SHARD_ID=lobby-2"},
				Project:  "proj",
				Instance: "lobby-2",
			},
		},
		{
			name:      "a Go package, which need not be a shard of world.toml",
			worldTOML: twoShards,
			shard:     "./cmd/tool",
			want:      shardbin.Target{Package: "./cmd/tool"},
		},
		{
			name:  "a Go package in a directory with no world.toml",
			shard: "example.com/game/shards/game",
			want:  shardbin.Target{Package: "example.com/game/shards/game"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			if tt.worldTOML != "" {
				dir = project(t, tt.worldTOML)
			}

			got, err := shardbin.Resolve(dir, tt.shard)
			require.NoError(t, err)

			tt.want.Dir = dir
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestResolveLeavesATickRateOfTheEnvironmentAlone(t *testing.T) {
	t.Setenv("WORLD_TICK_RATE", "60")

	dir := project(t, twoShards)

	got, err := shardbin.Resolve(dir, "game")
	require.NoError(t, err)
	assert.Equal(t, shardbin.Target{
		Dir: dir, Package: "./shards/game",
		Env:     []string{"WORLD_PROJECT=proj", "WORLD_SHARD_ID=game"},
		Project: "proj", Instance: "game",
	}, got)
}

func TestResolveLeavesTheNamesOfTheEnvironmentAlone(t *testing.T) {
	t.Setenv("WORLD_PROJECT", "elsewhere")
	t.Setenv("WORLD_SHARD_ID", "game-9")

	dir := project(t, twoShards)

	got, err := shardbin.Resolve(dir, "game")
	require.NoError(t, err)
	// The instance is still world.toml's: it names what `world start` runs.
	assert.Equal(t, shardbin.Target{
		Dir: dir, Package: "./shards/game", Env: []string{"WORLD_TICK_RATE=30"},
		Project: "proj", Instance: "game",
	}, got)
}

func TestResolveDefaultsToTheCurrentDirectory(t *testing.T) {
	dir := project(t, oneShard)
	t.Chdir(dir)

	got, err := shardbin.Resolve("", "")
	require.NoError(t, err)

	// The working directory is the temporary one by whatever name the system knows it.
	want, err := os.Getwd()
	require.NoError(t, err)
	assert.Equal(t, shardbin.Target{
		Dir: want, Package: "./shards/game",
		Env:     []string{"WORLD_PROJECT=proj", "WORLD_SHARD_ID=game"},
		Project: "proj", Instance: "game",
	}, got)
}

func TestResolveErrors(t *testing.T) {
	tests := []struct {
		name      string
		worldTOML string
		shard     string
		want      string
	}{
		{
			name:      "several shards and none named",
			worldTOML: twoShards,
			want:      "world.toml declares 2 shards (game, lobby): name the one to run",
		},
		{
			name:      "a name that is neither a shard nor a package",
			worldTOML: twoShards,
			shard:     "arena",
			want:      `"arena" is not a shard of world.toml (game, lobby)`,
		},
		{
			name:  "a shard ID with no world.toml to look it up in",
			shard: "game",
			want:  "name the shard's Go package to do without it",
		},
		{
			name: "no shard named and no world.toml",
			want: "failed to load world.toml",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			if tt.worldTOML != "" {
				dir = project(t, tt.worldTOML)
			}

			_, err := shardbin.Resolve(dir, tt.shard)
			require.ErrorContains(t, err, tt.want)
		})
	}
}

// TestRun runs a mode of a real main package through the go command: what the mode prints
// arrives as printed, the target's environment reaches it, and a mode that fails is an error
// whose noise Diagnostics takes out.
func TestRun(t *testing.T) {
	t.Parallel()

	target := shardbin.Target{Dir: "testdata", Package: "./echo", Env: []string{"SHARDBIN_TEST=from the target"}}

	var stdout, stderr bytes.Buffer
	require.NoError(t, shardbin.Run(t.Context(), target, &stdout, &stderr, "print", "one", "two"))
	assert.Equal(t, "mode=print args=[one two] env=from the target\n", stdout.String())
	assert.Empty(t, stderr.String())

	stdout.Reset()

	err := shardbin.Run(t.Context(), target, &stdout, &stderr, "fail")
	require.ErrorContains(t, err, "go run ./echo fail")
	assert.Equal(t, "said before failing\n", stdout.String())
	assert.Contains(t, stderr.String(), "exit status 3", "the go command's own line")
	assert.Equal(t, "the mode failed", shardbin.Diagnostics(stderr.Bytes()))

	stderr.Reset()

	missing := shardbin.Target{Dir: "testdata", Package: "./nope"}
	require.Error(t, shardbin.Run(t.Context(), missing, &stdout, &stderr, "print"))
	assert.NotEmpty(t, shardbin.Diagnostics(stderr.Bytes()), "the go command says what it could not build")
}

func TestDiagnostics(t *testing.T) {
	t.Parallel()

	assert.Empty(t, shardbin.Diagnostics(nil))
	assert.Empty(t, shardbin.Diagnostics([]byte("exit status 1\n")))
	assert.Equal(t, "first\nsecond", shardbin.Diagnostics([]byte("\nfirst\nsecond\nexit status 2\n\n")))
}

func TestDevUsesProjectAuth(t *testing.T) {
	for _, key := range []string{"WORLD_AUTH_MODE", "WORLD_ARGUS_AUTH_URL", "WORLD_ARGUS_AUTH_GAME_ID"} {
		t.Setenv(key, "")
		require.NoError(t, os.Unsetenv(key))
	}

	dir := project(t, oneShard+`
[auth]
mode = "argus"
url = "https://auth.example/game/"
`)

	for _, shard := range []string{"", "game", "./shards/game"} {
		target, err := shardbin.ResolveDev(dir, shard)
		require.NoError(t, err)
		assert.Contains(t, target.Env, "WORLD_AUTH_MODE=ARGUS")
		assert.Contains(t, target.Env, "WORLD_ARGUS_AUTH_URL=https://auth.example/game")
		assert.Contains(t, target.Env, "WORLD_ARGUS_AUTH_GAME_ID=org/proj")
	}

	offline, err := shardbin.Resolve(dir, "game")
	require.NoError(t, err)
	assert.NotContains(t, offline.Env, "WORLD_AUTH_MODE=ARGUS")

	t.Setenv("WORLD_ARGUS_AUTH_URL", "http://localhost:3000")
	t.Setenv("WORLD_AUTH_MODE", "")

	target, err := shardbin.ResolveDev(dir, "game")
	require.NoError(t, err)
	assert.NotContains(t, target.Env, "WORLD_ARGUS_AUTH_URL=https://auth.example/game")
	assert.NotContains(t, target.Env, "WORLD_AUTH_MODE=ARGUS")
	assert.Contains(t, target.Env, "WORLD_ARGUS_AUTH_GAME_ID=org/proj")
}

func TestDevPackageAuth(t *testing.T) {
	const pkg = "./shards/game"

	for _, dir := range []string{t.TempDir(), project(t, oneShard)} {
		target, err := shardbin.ResolveDev(dir, pkg)
		require.NoError(t, err)
		assert.Empty(t, target.Env)
	}

	dir := project(t, oneShard+"\n[auth]\nmode = \"argus\"\n")
	_, err := shardbin.ResolveDev(dir, pkg)
	require.ErrorContains(t, err, "url is required")
}

func TestPackagesAndPatternsShareDistinctShardRoots(t *testing.T) {
	t.Parallel()

	cfg := worldtoml.Config{Shards: []worldtoml.Shard{
		{ID: "chat"},
		{ID: "game", Path: "server/game"},
		{ID: "match", Path: "./server/game/"},
		{ID: "chat"},
	}}
	assert.Equal(t, []string{"./shards/chat", "./server/game"}, shardbin.Packages(cfg))
	assert.Equal(t, []string{"./shards/chat/...", "./server/game/..."}, shardbin.Patterns(cfg))
}

func TestPackageOf(t *testing.T) {
	t.Parallel()

	assert.Equal(t, "./shards/game", shardbin.PackageOf(worldtoml.Shard{ID: "game"}))
	assert.Equal(t, "./server", shardbin.PackageOf(worldtoml.Shard{ID: "game", Path: "server/"}))
	assert.Equal(t, "./server/game", shardbin.PackageOf(worldtoml.Shard{ID: "game", Path: "./server/game/"}))
	assert.Equal(t, ".", shardbin.PackageOf(worldtoml.Shard{ID: "game", Path: "."}))
	assert.Equal(t, ".", shardbin.PackageOf(worldtoml.Shard{ID: "game", Path: "./"}))
}

func TestDevFromGamePackage(t *testing.T) {
	t.Setenv("WORLD_ARGUS_AUTH_GAME_ID", "")
	require.NoError(t, os.Unsetenv("WORLD_ARGUS_AUTH_GAME_ID"))
	dir := project(t, oneShard+"\n[auth]\nmode='argus'\nurl='https://login.test'\n")
	child := filepath.Join(dir, "shards", "game")
	require.NoError(t, os.MkdirAll(child, 0o700))

	byID, err := shardbin.ResolveDev(child, "game")
	require.NoError(t, err)
	assert.Equal(t, dir, byID.Dir)
	assert.Equal(t, filepath.Join(dir, "snapshots", "game"), byID.DevSnapshots())

	pkg, err := shardbin.ResolveDev(child, ".")
	require.NoError(t, err)
	assert.Equal(t, child, pkg.Dir)
	assert.Equal(t, ".", pkg.Package)
	assert.Contains(t, pkg.Env, "WORLD_ARGUS_AUTH_GAME_ID=org/proj")
}
