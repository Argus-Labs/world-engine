package server_test

import (
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/world"
	"github.com/argus-labs/world-engine/world/server"
	"github.com/argus-labs/world-engine/world/session"
)

// TestATickRateNeedsAnInterval: a tick rate above MaxTickRate has a zero interval and is refused
// before the snapshot directory is opened or an address bound, by New and by Main's version mode.
func TestATickRateNeedsAnInterval(t *testing.T) {
	t.Parallel()

	factory := game(1, withSignals)

	for _, tc := range []struct{ rate, want int }{
		{0, world.DefaultTickRate},
		{world.MaxTickRate, world.MaxTickRate},
	} {
		opts := options(t, t.TempDir(), factory)
		opts.TickRate = tc.rate

		h, err := server.New(opts, factory)
		require.NoError(t, err, "rate %d", tc.rate)
		assert.Equal(t, tc.want, h.TickRate())
		require.NoError(t, h.Close())
	}

	dir := t.TempDir()
	opts := options(t, dir, factory)
	opts.TickRate = world.MaxTickRate + 1

	h, err := server.New(opts, factory)
	if h != nil {
		require.NoError(t, h.Close(), "a host that should not have started")
	}

	require.ErrorIs(t, err, world.ErrInvalidTickRate)
	require.ErrorContains(t, err, "WORLD_TICK_RATE")
	require.ErrorContains(t, err, strconv.Itoa(opts.TickRate))

	got := runMain(opts, factory, "version")
	assert.Equal(t, server.ExitUsage, got.code)
	assert.Contains(t, got.stderr, "WORLD_TICK_RATE")

	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	assert.Empty(t, entries, "nothing was opened: no lock, no host.json, no snapshots")
}

// TestSnapshotOptionsFromEnv checks v3 snapshot defaults, explicit WORLD_SNAPSHOT_RATE=0,
// WORLD_SNAPSHOT_KEEP, WORLD_ALLOW_NEWER_SNAPSHOT, and WORLD_MAX_HALTS validation.
func TestSnapshotOptionsFromEnv(t *testing.T) {
	clearHostEnv(t)

	// Unset defaults.
	opts := server.FromEnv()
	assert.Equal(t, server.DefaultSnapshotDir, opts.SnapshotDir)
	assert.Equal(t, server.DefaultSnapshotRate, opts.SnapshotRate)
	assert.False(t, opts.AllowNewerSnapshot)

	norm, err := server.Normalized(combatFromEnv())
	require.NoError(t, err)
	assert.Equal(t, server.DefaultKeepSnapshots, norm.KeepSnapshots)
	assert.Equal(t, server.DefaultMaxHaltsPerSnapshot, norm.MaxHaltsPerSnapshot)

	// Explicit WORLD_SNAPSHOT_RATE=0 disables periodic snapshots.
	t.Setenv("WORLD_SNAPSHOT_RATE", "0")
	t.Setenv("WORLD_SNAPSHOT_KEEP", "5")
	t.Setenv("WORLD_ALLOW_NEWER_SNAPSHOT", "true")
	t.Setenv("WORLD_MAX_HALTS", "7")

	opts = combatFromEnv()
	assert.Zero(t, opts.SnapshotRate)
	assert.Equal(t, 5, opts.KeepSnapshots)
	assert.True(t, opts.AllowNewerSnapshot)
	assert.Equal(t, 7, opts.MaxHaltsPerSnapshot)

	norm, err = server.Normalized(opts)
	require.NoError(t, err)
	assert.Zero(t, norm.SnapshotRate)
	assert.Equal(t, 5, norm.KeepSnapshots)
	assert.Equal(t, 7, norm.MaxHaltsPerSnapshot)

	// Negative keep / max halts are refused before touching the directory.
	factory := game(1)

	for _, key := range []string{"WORLD_SNAPSHOT_KEEP", "WORLD_MAX_HALTS"} {
		t.Run(key, func(t *testing.T) {
			dir := t.TempDir()
			t.Setenv("WORLD_SNAPSHOT_DIR", dir)
			t.Setenv(key, "-1")

			requireRefused(t, combatFromEnv(), factory, key)

			entries, err := os.ReadDir(dir)
			require.NoError(t, err)
			assert.Empty(t, entries)
		})
	}
}

func TestDefineBuildsWorldDefinition(t *testing.T) {
	t.Parallel()

	factory := game(2)
	lock, codecs := wireForFactory(t, factory)

	def := server.Define(factory, lock, codecs, func(opts *server.Options) {
		opts.TickRate = 60
		opts.Outbox = world.OutboxLimits{Messages: 4}
	})

	assert.Equal(t, 60, def.Options().TickRate)
	assert.Equal(t, 4, def.Options().Outbox.Messages)

	w, err := world.NewDefinition(def)
	require.NoError(t, err)
	require.NoError(t, w.Close())
}

func TestInvalidPlayerAuthLeavesSnapshotDirUntouched(t *testing.T) {
	t.Parallel()

	factory := game(1)
	dir := t.TempDir()
	opts := options(t, dir, factory)
	opts.Authenticator = nil
	opts.AuthMode = session.AuthModeArgus
	opts.ArgusAuthURL = "https://auth.example"

	_, err := server.New(opts, factory)
	require.ErrorContains(t, err, "argus auth game ID")

	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	assert.Empty(t, entries)
}

func TestInvalidSessionLimitsLeaveSnapshotDirAlone(t *testing.T) {
	clearHostEnv(t)

	factory := game(1)

	for key, value := range map[string]string{
		"WORLD_MAX_SESSIONS":      "-1",
		"WORLD_MAX_PENDING":       "2147483647",
		"WORLD_MAX_MESSAGE_BYTES": "-1",
		"WORLD_LAG_LIMIT":         "-1s",
		"WORLD_QUEUE_BYTES":       "-1",
		"WORLD_COMMAND_BURST":     "-1",
		"WORLD_COMMAND_RATE":      "NaN",
	} {
		t.Run(key, func(t *testing.T) {
			dir := t.TempDir()
			t.Setenv("WORLD_SNAPSHOT_DIR", dir)
			t.Setenv(key, value)
			requireRefused(t, combatFromEnv(), factory, key)

			entries, err := os.ReadDir(dir)
			require.NoError(t, err)
			assert.Empty(t, entries)
		})
	}
}

func TestNegativeServerOptionsAreRejected(t *testing.T) {
	t.Parallel()

	factory := game(1)

	for _, tc := range []struct {
		name   string
		mutate func(*server.Options)
		want   string
	}{
		{"negative MaxCatchUp", func(o *server.Options) { o.MaxCatchUp = -1 }, "MaxCatchUp"},
		{"negative ShutdownTimeout", func(o *server.Options) { o.ShutdownTimeout = -time.Second }, "ShutdownTimeout"},
		{"negative DebugStateLimit", func(o *server.Options) { o.DebugStateLimit = -1 }, "DebugStateLimit"},
		{"negative KeepSnapshots", func(o *server.Options) { o.KeepSnapshots = -1 }, "KeepSnapshots"},
		{"negative MaxHaltsPerSnapshot", func(o *server.Options) { o.MaxHaltsPerSnapshot = -1 }, "MaxHaltsPerSnapshot"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			opts := options(t, t.TempDir(), factory)
			tc.mutate(&opts)

			_, err := server.Normalized(opts)
			require.ErrorContains(t, err, tc.want)
		})
	}
}

func TestWhitespaceAuthModeReportsSingleError(t *testing.T) {
	clearHostEnv(t)

	factory := game(1)

	t.Setenv("WORLD_SNAPSHOT_DIR", t.TempDir())
	t.Setenv("WORLD_AUTH_MODE", "   ")

	_, err := server.New(combatFromEnv(), factory)
	require.Error(t, err)
	assert.Equal(t, 1, strings.Count(err.Error(), "WORLD_AUTH_MODE"), "error: %v", err)
}
