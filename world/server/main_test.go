package server_test

import (
	"bytes"
	"encoding/hex"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/world"
	"github.com/argus-labs/world-engine/world/server"
	"github.com/argus-labs/world-engine/world/session"
	"github.com/argus-labs/world-engine/world/wire"
)

// mainResult is what one run of Main printed and returned.
type mainResult struct {
	code   int
	stdout string
	stderr string
}

func runMain(opts server.Options, factory world.Factory, args ...string) mainResult {
	var stdout, stderr bytes.Buffer

	code := server.RunMain(args, &stdout, &stderr, opts, factory)

	return mainResult{code: code, stdout: stdout.String(), stderr: stderr.String()}
}

// combatOnly returns the base game factory and its strict wire Lock + Codecs.
func combatOnly(tb testing.TB) (world.Factory, server.Options) {
	tb.Helper()

	factory := game(0)
	lock, codecs := wireForFactory(tb, factory)

	return factory, server.Options{Lock: lock, Codecs: codecs}
}

// TestMainVersion: `version` prints the protocol epoch and the schema hash of the build, one
// key=value a line, and nothing else.
func TestMainVersion(t *testing.T) {
	t.Parallel()

	factory, opts := combatOnly(t)

	shard, err := world.New(factory)
	require.NoError(t, err)

	defer func() { _ = shard.Close() }()

	catalog, err := wire.BindText(shard.Schema(), opts.Lock, wire.WithCodecs(opts.Codecs...))
	require.NoError(t, err)

	hash := catalog.SchemaHash()

	got := runMain(opts, factory, "version")
	require.Equal(t, server.ExitOK, got.code, got.stderr)
	assert.Equal(t, fmt.Sprintf("protocol_epoch=%d\nschema_hash=%s\n",
		catalog.Epoch(), hex.EncodeToString(hash[:])), got.stdout)
	assert.Empty(t, got.stderr)

	// A build whose lock is stale has no version to speak of.
	stale := opts
	stale.Lock, _ = wireForFactory(t, game(0, withTrouble))

	got = runMain(stale, factory, "version")
	assert.Equal(t, server.ExitUsage, got.code)
	assert.Empty(t, got.stdout)
	assert.Contains(t, got.stderr, "does not match its wire lock")
}

// TestMainRefusesWhatItDoesNotKnow: a mode or flag Main does not know (including removed v2
// replay and schedule modes) is a usage error and prints nothing on stdout.
func TestMainRefusesWhatItDoesNotKnow(t *testing.T) {
	t.Parallel()

	factory, opts := combatOnly(t)

	for _, args := range [][]string{
		{"serve"},
		{"--json", "extra"},
		{"schedule"},
		{"replay"},
		{"version", "extra"},
		{"--unknown"},
	} {
		got := runMain(opts, factory, args...)
		assert.Equal(t, server.ExitUsage, got.code, "%v", args)
		assert.Empty(t, got.stdout, "%v", args)
		assert.NotEmpty(t, got.stderr, "%v", args)
	}

	got := runMain(opts, factory, "help")
	assert.Equal(t, server.ExitOK, got.code)
	assert.Contains(t, got.stdout, "version")
	assert.NotContains(t, got.stdout, "replay")
	assert.NotContains(t, got.stdout, "schedule")

	// Missing lock is reported.
	got = runMain(server.Options{}, factory, "version")
	assert.Equal(t, server.ExitUsage, got.code)
	assert.Contains(t, got.stderr, "Options.Lock")
}

// -------------------------------------------------------------------------------------------------
// Environment options
// -------------------------------------------------------------------------------------------------

func TestHostOptionsAreLocalToEachGame(t *testing.T) {
	clearHostEnv(t)

	dir := t.TempDir()

	t.Setenv("WORLD_PROJECT", "example")
	t.Setenv("WORLD_SHARD_ID", "eu-1")
	t.Setenv("WORLD_TICK_RATE", "30")
	t.Setenv("WORLD_GENESIS", "2031-02-03T04:05:06Z")
	t.Setenv("WORLD_SNAPSHOT_DIR", dir)
	t.Setenv("WORLD_SNAPSHOT_RATE", "90")
	t.Setenv("WORLD_SNAPSHOT_KEEP", "4")
	t.Setenv("WORLD_ALLOW_NEWER_SNAPSHOT", "true")
	t.Setenv("WORLD_MAX_HALTS", "5")
	t.Setenv("WORLD_DEBUG", "true")
	t.Setenv("WORLD_MANAGEMENT_LISTEN", "127.0.0.1:0")
	t.Setenv("WORLD_MANAGEMENT_TOKEN", "operator-token")
	t.Setenv("WORLD_DEBUG_STATE_LIMIT", "4096")
	t.Setenv("WORLD_MAX_SESSIONS", "32")
	t.Setenv("WORLD_MAX_PENDING", "128")
	t.Setenv("WORLD_MAX_MESSAGE_BYTES", "32768")
	t.Setenv("WORLD_COMMAND_RATE", "7.5")
	t.Setenv("WORLD_LAG_LIMIT", "3s")

	factory, wired := combatOnly(t)

	opts := server.FromEnv()
	opts.Lock, opts.Codecs = wired.Lock, wired.Codecs
	opts.Listen = "127.0.0.1:0"
	opts.Project += "!"

	other := server.FromEnv()
	assert.Equal(t, "example", other.Project)
	assert.Empty(t, other.Lock)
	assert.Empty(t, other.Codecs)

	assert.Equal(t, "example!", opts.Project)
	assert.Equal(t, "eu-1", opts.ShardID)
	assert.Equal(t, 30, opts.TickRate)
	assert.Equal(t, time.Date(2031, 2, 3, 4, 5, 6, 0, time.UTC), opts.Genesis.UTC())
	assert.Equal(t, "127.0.0.1:0", opts.Listen)
	assert.Equal(t, dir, opts.SnapshotDir)
	assert.Equal(t, uint64(90), opts.SnapshotRate)
	assert.Equal(t, 4, opts.KeepSnapshots)
	assert.True(t, opts.AllowNewerSnapshot)
	assert.Equal(t, 5, opts.MaxHaltsPerSnapshot)
	assert.True(t, opts.Debug)
	assert.Equal(t, "127.0.0.1:0", opts.ManagementListen)
	assert.Equal(t, "operator-token", opts.ManagementToken)
	assert.Equal(t, 4096, opts.DebugStateLimit)
	assert.Equal(t, session.AuthModeDev, opts.AuthMode)
	assert.Equal(t, 32, opts.Sessions.MaxSessions)
	assert.Equal(t, 128, opts.Sessions.MaxPending)
	assert.Equal(t, 32768, opts.Sessions.MaxMessageBytes)
	assert.InDelta(t, 7.5, opts.Sessions.CommandRate, 0)
	assert.Equal(t, 3*time.Second, opts.Sessions.LagLimit)
	assert.Equal(t, wired.Lock, opts.Lock)
	assert.Len(t, opts.Codecs, len(wired.Codecs))

	// The options boot a shard as they are.
	h, err := server.New(opts, factory)
	require.NoError(t, err)
	assert.NotNil(t, h.ManagementAddr())
	require.NoError(t, h.Close())

	// Serving and version share the same explicit options.
	got := runMain(opts, factory, "version")
	assert.Equal(t, server.ExitOK, got.code, got.stderr)

	// What does not parse is reported when the options are used, not when they are read.
	t.Setenv("WORLD_GENESIS", "yesterday")
	t.Setenv("WORLD_SNAPSHOT_KEEP", "many")

	_, err = server.New(server.FromEnv(), factory)
	require.ErrorContains(t, err, "WORLD_GENESIS")
	require.ErrorContains(t, err, "WORLD_SNAPSHOT_KEEP")

	got = runMain(server.FromEnv(), factory, "version")
	assert.Equal(t, server.ExitUsage, got.code)
	assert.Contains(t, got.stderr, "WORLD_GENESIS")

	t.Setenv("WORLD_TICK_RATE", "fast")

	_, err = server.New(server.FromEnv(), factory)
	require.ErrorContains(t, err, "WORLD_TICK_RATE")
}

// combatFromEnv binds test listeners to ephemeral ports, including the management listener.
func combatFromEnv() server.Options {
	lock, codecs, err := wireForFactoryErr(game(0))
	if err != nil {
		panic(err)
	}

	opts := server.FromEnv()
	opts.Lock, opts.Codecs = lock, codecs
	opts.Listen = "127.0.0.1:0"
	opts.ManagementListen = "127.0.0.1:0"

	return opts
}

// TestArgusModeNeedsItsURLAndGameID: a shard told to authenticate with Argus does not start
// without the provider's URL and the game the tokens must be for.
func TestArgusModeNeedsItsURLAndGameID(t *testing.T) {
	clearHostEnv(t)

	factory, _ := combatOnly(t)

	t.Setenv("WORLD_SNAPSHOT_DIR", t.TempDir())
	t.Setenv("WORLD_AUTH_MODE", "ARGUS")

	_, err := server.New(combatFromEnv(), factory)
	require.ErrorContains(t, err, "argus auth URL cannot be empty")

	t.Setenv("WORLD_ARGUS_AUTH_URL", "https://auth.example")

	_, err = server.New(combatFromEnv(), factory)
	require.ErrorContains(t, err, "argus auth game ID")

	t.Setenv("WORLD_AUTH_MODE", "NONE")

	_, err = server.New(combatFromEnv(), factory)
	require.ErrorContains(t, err, "WORLD_AUTH_MODE")
}

// clearHostEnv unsets, for the rest of the test, every variable the host reads under either name.
func clearHostEnv(t *testing.T) {
	t.Helper()

	for _, key := range server.EnvKeys() {
		for _, name := range []string{key, "CARDINAL_" + strings.TrimPrefix(key, "WORLD_")} {
			t.Setenv(name, "")
			require.NoError(t, os.Unsetenv(name))
		}
	}
}

// requireRefused fails unless New refuses the options with an error containing want.
func requireRefused(t *testing.T, opts server.Options, factory world.Factory, want string) {
	t.Helper()

	h, err := server.New(opts, factory)
	if h != nil {
		require.NoError(t, h.Close())
	}

	require.ErrorContains(t, err, want)
}

func envLookup(env map[string]string) func(string) (string, bool) {
	return func(name string) (string, bool) {
		v, ok := env[name]

		return v, ok
	}
}

// TestRenamedEnv: each CARDINAL_* variable the host reads as WORLD_* is refused when set without
// its new name, or set to a different value; both names with one value pass.
func TestRenamedEnv(t *testing.T) {
	t.Parallel()

	keys := server.EnvKeys()
	require.Len(t, keys, 28, "the variables of the package documentation's Environment section")

	for _, key := range keys {
		require.True(t, strings.HasPrefix(key, "WORLD_"), key)

		old := "CARDINAL_" + strings.TrimPrefix(key, "WORLD_")

		require.NoError(t, server.RenamedEnv(envLookup(nil)), key)
		require.NoError(t, server.RenamedEnv(envLookup(map[string]string{key: "1"})), key)
		require.NoError(t, server.RenamedEnv(envLookup(map[string]string{key: "1", old: "1"})), key)
		require.ErrorContains(t, server.RenamedEnv(envLookup(map[string]string{old: "1"})),
			old+" is set and "+key+" is not", key)
		require.ErrorContains(t, server.RenamedEnv(envLookup(map[string]string{old: "1", key: "2"})),
			old+" and "+key+" are set to different values", key)
		require.ErrorContains(t, server.RenamedEnv(envLookup(map[string]string{old: "1", key: ""})),
			old+" and "+key+" are set to different values", key)
	}

	require.NoError(t, server.RenamedEnv(envLookup(map[string]string{
		"CARDINAL_MODE": "LEADER", "CARDINAL_SNAPSHOT_STORAGE_TYPE": "NATS",
	})))
}

// TestHostRefusesTheOldEnvNames: a CARDINAL_* variable set without the WORLD_* variable the host
// reads in its place stops the host, named under both names.
func TestHostRefusesTheOldEnvNames(t *testing.T) {
	clearHostEnv(t)

	factory, _ := combatOnly(t)

	t.Setenv("WORLD_SNAPSHOT_DIR", t.TempDir())

	for _, key := range server.EnvKeys() {
		name := strings.TrimPrefix(key, "WORLD_")
		if name == "SNAPSHOT_DIR" {
			continue // set for every case: covered by TestRenamedEnv
		}

		t.Run(name, func(t *testing.T) {
			t.Setenv("CARDINAL_"+name, "1")

			requireRefused(t, combatFromEnv(), factory, "CARDINAL_"+name+" is set and WORLD_"+name+" is not")

			got := runMain(combatFromEnv(), factory, "version")
			assert.Equal(t, server.ExitUsage, got.code)
			assert.Contains(t, got.stderr, "CARDINAL_"+name)
		})
	}

	t.Run("every one is named, beside what does not parse", func(t *testing.T) {
		t.Setenv("CARDINAL_PROJECT", "example")
		t.Setenv("CARDINAL_AUTH_MODE", "ARGUS")
		t.Setenv("WORLD_TICK_RATE", "fast")

		_, err := server.New(combatFromEnv(), factory)
		require.ErrorContains(t, err, "CARDINAL_PROJECT is set and WORLD_PROJECT is not")
		require.ErrorContains(t, err, "CARDINAL_AUTH_MODE is set and WORLD_AUTH_MODE is not")
		require.ErrorContains(t, err, "WORLD_TICK_RATE")
	})

	t.Run("both names", func(t *testing.T) {
		for name, value := range map[string]string{
			"SHARD_ID":           "eu-1",
			"PROJECT":            "example",
			"TICK_RATE":          "30",
			"AUTH_MODE":          "DEV",
			"ARGUS_AUTH_URL":     "https://auth.example",
			"ARGUS_AUTH_GAME_ID": "example",
			"DEBUG":              "true",
		} {
			t.Setenv("CARDINAL_"+name, value)
			t.Setenv("WORLD_"+name, value)
		}

		t.Setenv("CARDINAL_MODE", "PRODUCTION")
		t.Setenv("CARDINAL_SNAPSHOT_STORAGE_TYPE", "NATS")

		h, err := server.New(combatFromEnv(), factory)
		require.NoError(t, err)
		require.NoError(t, h.Close())
	})
}

// TestHostAuthModeIsNeverAGuess: an auth mode left blank is refused rather than read as DEV, an
// old and a new name that disagree are refused, and DEV chosen only by default serves on a
// loopback address alone.
func TestHostAuthModeIsNeverAGuess(t *testing.T) {
	clearHostEnv(t)

	factory, _ := combatOnly(t)
	listen := "127.0.0.1:0"
	fromEnv := func() server.Options {
		opts := combatFromEnv()
		opts.Listen = listen

		return opts
	}

	t.Setenv("WORLD_SNAPSHOT_DIR", t.TempDir())

	t.Run("absent, on loopback: DEV", func(t *testing.T) {
		h, err := server.New(fromEnv(), factory)
		require.NoError(t, err)
		require.NoError(t, h.Close())
	})

	t.Run("blank", func(t *testing.T) {
		t.Setenv("WORLD_AUTH_MODE", "")

		requireRefused(t, fromEnv(), factory, "WORLD_AUTH_MODE is set and empty")
	})

	t.Run("blank beside the old name", func(t *testing.T) {
		t.Setenv("CARDINAL_AUTH_MODE", "ARGUS")
		t.Setenv("WORLD_AUTH_MODE", "")

		requireRefused(t, fromEnv(), factory, "CARDINAL_AUTH_MODE and WORLD_AUTH_MODE are set to different values")
	})

	t.Run("the pair disagrees", func(t *testing.T) {
		t.Setenv("CARDINAL_AUTH_MODE", "ARGUS")
		t.Setenv("WORLD_AUTH_MODE", "DEV")

		requireRefused(t, fromEnv(), factory, "CARDINAL_AUTH_MODE and WORLD_AUTH_MODE are set to different values")
	})

	t.Run("the new name alone", func(t *testing.T) {
		t.Setenv("WORLD_AUTH_MODE", "ARGUS")
		t.Setenv("WORLD_ARGUS_AUTH_URL", "https://auth.example")
		t.Setenv("WORLD_ARGUS_AUTH_GAME_ID", "example")

		opts := fromEnv()
		assert.Equal(t, session.AuthModeArgus, opts.AuthMode)
	})

	listen = "0.0.0.0:0"

	t.Run("absent, on every interface", func(t *testing.T) {
		_, err := server.Normalized(fromEnv())
		require.ErrorContains(t, err, "set WORLD_AUTH_MODE=DEV to serve on it that way")

		requireRefused(t, fromEnv(), factory, "set WORLD_AUTH_MODE=DEV to serve on it that way")
	})

	t.Run("absent, on the default address", func(t *testing.T) {
		opts := fromEnv()
		opts.Listen = ""

		_, err := server.Normalized(opts)
		require.ErrorContains(t, err, server.DefaultListen+" is not a loopback address")
	})

	t.Run("DEV said, on every interface", func(t *testing.T) {
		t.Setenv("WORLD_AUTH_MODE", "DEV")

		got, err := server.Normalized(fromEnv())
		require.NoError(t, err)
		assert.Equal(t, session.AuthModeDev, got.AuthMode)
	})
}
