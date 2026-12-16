package server_test

import (
	"encoding/hex"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/world"
	"github.com/argus-labs/world-engine/world/journal"
	"github.com/argus-labs/world-engine/world/server"
	"github.com/argus-labs/world-engine/world/session"
	"github.com/argus-labs/world-engine/world/worldtest"
)

// TestATickRateNeedsAnInterval is the review's F14: a host took a tick rate above a billion ticks
// a second, whose tick has an interval of zero, served with it, and panicked at its first boundary
// on a division by that interval. Such a rate is refused before the journal directory is opened
// or an address bound, by New and by the modes of Main that build the shard. The greatest rate
// with an interval, a tick a nanosecond, boots, and so does the default.
func TestATickRateNeedsAnInterval(t *testing.T) {
	t.Parallel()

	mods := game(1, session.Module())

	for _, tc := range []struct{ rate, want int }{
		{0, world.DefaultTickRate},
		{world.MaxTickRate, world.MaxTickRate},
	} {
		opts := options(t, t.TempDir(), mods)
		opts.TickRate = tc.rate

		h, err := server.New(opts, mods...)
		require.NoError(t, err, "rate %d", tc.rate)
		assert.Equal(t, tc.want, h.TickRate())
		require.NoError(t, h.Close())
	}

	dir := t.TempDir()
	opts := options(t, dir, mods)
	opts.TickRate = world.MaxTickRate + 1

	h, err := server.New(opts, mods...)
	if h != nil {
		require.NoError(t, h.Close(), "a host that should not have started")
	}

	require.ErrorIs(t, err, world.ErrInvalidTickRate)
	require.ErrorContains(t, err, "WORLD_TICK_RATE")
	require.ErrorContains(t, err, strconv.Itoa(opts.TickRate))

	for _, mode := range [][]string{{"replay", "--journal", dir}, {"schedule"}, {"version"}} {
		got := runMain(opts, mods, mode...)
		assert.Equal(t, server.ExitUsage, got.code, mode[0])
		assert.Contains(t, got.stderr, "WORLD_TICK_RATE", mode[0])
	}

	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	assert.Empty(t, entries, "nothing was opened: no lock, no host.json, no log")
}

// TestLinksNeedASyncedJournal is the host's part of the review's F13. Under
// WORLD_JOURNAL_SYNC=none a link was told that a tick was durable once it was written, and
// published the tick's messages and acknowledged its deliveries on a tick that a crash of the
// machine could take back. A shard with links does not start on such a journal, unless told to
// accept that loss; one without links does, and so do the modes that do not serve.
func TestLinksNeedASyncedJournal(t *testing.T) {
	t.Parallel()

	mods := game(1, session.Module())

	dir := t.TempDir()
	opts := options(t, dir, mods)
	opts.Sync = journal.SyncNone
	opts.Links = []server.Link{&recordingLink{}}

	h, err := server.New(opts, mods...)
	if h != nil {
		require.NoError(t, h.Close(), "a host that should not have started")
	}

	require.ErrorContains(t, err, "WORLD_JOURNAL_SYNC=none")
	require.ErrorContains(t, err, "WORLD_UNSYNCED_EFFECTS=true")

	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	assert.Empty(t, entries, "nothing was opened")

	// The modes that do not serve run no links.
	for _, mode := range []string{"schedule", "version"} {
		got := runMain(opts, mods, mode)
		assert.Equal(t, server.ExitOK, got.code, "%s: %s", mode, got.stderr)
	}

	// Told to accept the loss, it starts.
	opts.UnsyncedEffects = true

	h, err = server.New(opts, mods...)
	require.NoError(t, err)
	require.NoError(t, h.Close())

	// So do a shard with links on a journal that syncs, and one with none on a journal that does not.
	for _, tc := range []struct {
		sync  journal.SyncPolicy
		links []server.Link
	}{
		{journal.SyncBatch, []server.Link{&recordingLink{}}},
		{journal.SyncNone, nil},
	} {
		other := options(t, t.TempDir(), mods)
		other.Sync, other.Links = tc.sync, tc.links

		started, err := server.New(other, mods...)
		require.NoError(t, err)
		require.NoError(t, started.Close())
	}
}

// TestSimVersionPinFromTheEnvironment: WORLD_SIM_VERSION pins the simulation version as
// Options.SimVersion does, and the version mode prints the pin. It is parsed strictly: anything
// but 64 hexadecimal digits, and the zero version, which would mean "derive one", is refused,
// by New and by the modes of Main, and names the variable (review F1). Not parallel: it sets the
// environment.
func TestSimVersionPinFromTheEnvironment(t *testing.T) {
	mods, _ := combatOnly()

	t.Setenv("WORLD_JOURNAL_DIR", t.TempDir())

	const pin = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

	for _, text := range []string{pin, strings.ToUpper(pin)} {
		t.Setenv("WORLD_SIM_VERSION", text)

		opts := combatFromEnv()
		assert.Equal(t, pin, hex.EncodeToString(opts.SimVersion[:]))

		h, err := server.New(opts, mods...)
		require.NoError(t, err)
		assert.Equal(t, opts.SimVersion, h.SimVersion())
		require.NoError(t, h.Close())

		got := runMain(combatFromEnv(), mods, "version")
		require.Equal(t, server.ExitOK, got.code, got.stderr)
		assert.Contains(t, got.stdout, "\nsim_version="+pin+"\n")
	}

	for _, text := range []string{
		"0123",
		pin[:63],
		pin + "0",
		"0x" + pin[:62],
		" " + pin[:63],
		pin[:63] + "\n",
		strings.Repeat("g", 64),
		strings.Repeat("0", 64),
	} {
		t.Setenv("WORLD_SIM_VERSION", text)

		_, err := server.New(combatFromEnv(), mods...)
		require.ErrorContains(t, err, "WORLD_SIM_VERSION", "%q", text)

		got := runMain(combatFromEnv(), mods, "version")
		assert.Equal(t, server.ExitUsage, got.code, "%q", text)
		assert.Empty(t, got.stdout, "%q", text)
		assert.Contains(t, got.stderr, "WORLD_SIM_VERSION", "%q", text)
	}
}

type scheduled struct{}

func (scheduled) Run(world.Tick) {}

func TestDefinitionPreservesStageOrder(t *testing.T) {
	t.Parallel()

	stages := []world.StageName{"second", "first"}
	mods := []world.ModuleDef{
		world.Module("a", world.Stage("first", world.System(scheduled{}))),
		world.Module("b", world.Stage("second", world.System(scheduled{}))),
	}
	game := server.Define(mods, "", nil, func(opts *server.Options) {
		opts.Stages = stages
	})
	stages[0] = "changed"

	w, err := world.New(game)
	require.NoError(t, err)
	require.Len(t, w.Schedule(), 2)
	assert.Equal(t, world.StageName("second"), w.Schedule()[0].Stage)
	h := worldtest.New(t, game)
	assert.Equal(t, w.Schedule(), h.Schedule())
}

func TestInvalidPlayerAuthLeavesJournalUntouched(t *testing.T) {
	t.Parallel()

	mods, _ := combatOnly()
	dir := t.TempDir()
	opts := options(t, dir, mods)
	opts.Authenticator = nil
	opts.AuthMode = session.AuthModeArgus
	opts.ArgusAuthURL = "https://auth.example"
	_, err := server.New(opts, mods...)
	require.ErrorContains(t, err, "argus auth game ID")

	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	assert.Empty(t, entries)
}

func TestInvalidSessionLimitsLeaveJournalAlone(t *testing.T) {
	clearHostEnv(t)

	mods, _ := combatOnly()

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
			t.Setenv("WORLD_JOURNAL_DIR", dir)
			t.Setenv(key, value)
			requireRefused(t, combatFromEnv(), mods, key)

			entries, err := os.ReadDir(dir)
			require.NoError(t, err)
			assert.Empty(t, entries)
		})
	}
}

func TestWorldRunReturnsStartupErrorsToCaller(t *testing.T) {
	clearHostEnv(t)

	// Run must ignore this test process's flags. Only world.Main owns
	// argument parsing and the process exit code.
	t.Setenv("WORLD_JOURNAL_DIR", t.TempDir())
	t.Setenv("WORLD_TICK_RATE", "invalid")

	game := server.Define([]world.ModuleDef{world.Module("game")}, "", nil)

	w, err := world.New(game)
	require.NoError(t, err)
	require.ErrorContains(t, w.Run(), "WORLD_TICK_RATE")
}

func TestNegativeServerOptionsAreRejected(t *testing.T) {
	t.Parallel()

	mods, _ := combatOnly()

	for _, tc := range []struct {
		name   string
		mutate func(*server.Options)
		want   string
	}{
		{"negative MaxCatchUp", func(o *server.Options) { o.MaxCatchUp = -1 }, "MaxCatchUp"},
		{"negative ShutdownTimeout", func(o *server.Options) { o.ShutdownTimeout = -time.Second }, "ShutdownTimeout"},
		{"negative DebugStateLimit", func(o *server.Options) { o.DebugStateLimit = -1 }, "DebugStateLimit"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			opts := options(t, t.TempDir(), mods)
			tc.mutate(&opts)

			_, err := server.Normalized(opts)
			require.ErrorContains(t, err, tc.want)
		})
	}
}

func TestWhitespaceAuthModeReportsSingleError(t *testing.T) {
	clearHostEnv(t)

	mods, _ := combatOnly()

	t.Setenv("WORLD_JOURNAL_DIR", t.TempDir())
	t.Setenv("WORLD_AUTH_MODE", "   ")

	_, err := server.New(combatFromEnv(), mods...)
	require.Error(t, err)
	assert.Equal(t, 1, strings.Count(err.Error(), "WORLD_AUTH_MODE"), "error: %v", err)
}
