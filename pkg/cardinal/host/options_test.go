package host_test

import (
	"encoding/hex"
	"os"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/pkg/cardinal"
	"github.com/argus-labs/world-engine/pkg/cardinal/host"
	"github.com/argus-labs/world-engine/pkg/cardinal/journal"
	"github.com/argus-labs/world-engine/pkg/cardinal/transport"
)

// TestATickRateNeedsAnInterval is the review's F14: a host took a tick rate above a billion ticks
// a second, whose tick has an interval of zero, served with it, and panicked at its first boundary
// on a division by that interval. Such a rate is refused before the journal directory is opened
// or an address bound, by New and by the modes of Main that build the shard. The greatest rate
// with an interval, a tick a nanosecond, boots, and so does the default.
func TestATickRateNeedsAnInterval(t *testing.T) {
	t.Parallel()

	mods := game(1, transport.Module())

	for _, tc := range []struct{ rate, want int }{
		{0, cardinal.DefaultTickRate},
		{cardinal.MaxTickRate, cardinal.MaxTickRate},
	} {
		opts := options(t, t.TempDir(), mods)
		opts.TickRate = tc.rate

		h, err := host.New(opts, mods...)
		require.NoError(t, err, "rate %d", tc.rate)
		assert.Equal(t, tc.want, h.TickRate())
		require.NoError(t, h.Close())
	}

	dir := t.TempDir()
	opts := options(t, dir, mods)
	opts.TickRate = cardinal.MaxTickRate + 1

	h, err := host.New(opts, mods...)
	if h != nil {
		require.NoError(t, h.Close(), "a host that should not have started")
	}

	require.ErrorIs(t, err, cardinal.ErrInvalidTickRate)
	require.ErrorContains(t, err, "CARDINAL_TICK_RATE")
	require.ErrorContains(t, err, strconv.Itoa(opts.TickRate))

	for _, mode := range [][]string{{"replay", "--journal", dir}, {"schedule"}, {"version"}} {
		got := runMain(opts, mods, mode...)
		assert.Equal(t, host.ExitUsage, got.code, mode[0])
		assert.Contains(t, got.stderr, "CARDINAL_TICK_RATE", mode[0])
	}

	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	assert.Empty(t, entries, "nothing was opened: no lock, no host.json, no log")
}

// TestLinksNeedASyncedJournal is the host's part of the review's F13. Under
// CARDINAL_JOURNAL_SYNC=none a link was told that a tick was durable once it was written, and
// published the tick's messages and acknowledged its deliveries on a tick that a crash of the
// machine could take back. A shard with links does not start on such a journal, unless told to
// accept that loss; one without links does, and so do the modes that do not serve.
func TestLinksNeedASyncedJournal(t *testing.T) {
	t.Parallel()

	mods := game(1, transport.Module())

	dir := t.TempDir()
	opts := options(t, dir, mods)
	opts.Sync = journal.SyncNone
	opts.Links = []host.Link{&recordingLink{}}

	h, err := host.New(opts, mods...)
	if h != nil {
		require.NoError(t, h.Close(), "a host that should not have started")
	}

	require.ErrorContains(t, err, "CARDINAL_JOURNAL_SYNC=none")
	require.ErrorContains(t, err, "CARDINAL_UNSYNCED_EFFECTS=true")

	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	assert.Empty(t, entries, "nothing was opened")

	// The modes that do not serve run no links.
	for _, mode := range []string{"schedule", "version"} {
		got := runMain(opts, mods, mode)
		assert.Equal(t, host.ExitOK, got.code, "%s: %s", mode, got.stderr)
	}

	// Told to accept the loss, it starts.
	opts.UnsyncedEffects = true

	h, err = host.New(opts, mods...)
	require.NoError(t, err)
	require.NoError(t, h.Close())

	// So do a shard with links on a journal that syncs, and one with none on a journal that does not.
	for _, tc := range []struct {
		sync  journal.SyncPolicy
		links []host.Link
	}{
		{journal.SyncBatch, []host.Link{&recordingLink{}}},
		{journal.SyncNone, nil},
	} {
		other := options(t, t.TempDir(), mods)
		other.Sync, other.Links = tc.sync, tc.links

		started, err := host.New(other, mods...)
		require.NoError(t, err)
		require.NoError(t, started.Close())
	}
}

// TestDurableCommandsNeedASyncedJournal is D5 of the review's F1 and F13: the reply to a durable
// command is an external effect, as what a link publishes is. It is sent once its tick is
// durable, which under CARDINAL_JOURNAL_SYNC=none is once it is written, and a crash of the
// machine can take that tick back after the client was told the outcome. A shard that declares a
// durable command does not start on such a journal, unless told to accept that loss, and writes
// nothing to the directory; the modes that do not serve run, and so does the shard on a journal
// that syncs, or without the mark.
func TestDurableCommandsNeedASyncedJournal(t *testing.T) {
	t.Parallel()

	mods := game(1, transport.Module(), vaultModule(cardinal.Durable()))

	dir := t.TempDir()
	opts := options(t, dir, mods)
	opts.Sync = journal.SyncNone

	h, err := host.New(opts, mods...)
	if h != nil {
		require.NoError(t, h.Close(), "a host that should not have started")
	}

	require.ErrorContains(t, err, "CARDINAL_JOURNAL_SYNC=none")
	require.ErrorContains(t, err, "vault.Deposit is")
	require.ErrorContains(t, err, "CARDINAL_UNSYNCED_EFFECTS=true")

	// The directory is locked while the shard is built, and nothing is written to it.
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)

	for _, entry := range entries {
		assert.Equal(t, "LOCK", entry.Name(), "only the lock: no host.json, no log, no snapshot")
	}

	// From the environment it is a configuration that cannot start.
	got := runMain(opts, mods)
	assert.Equal(t, host.ExitUsage, got.code, "%s", got.stderr)
	assert.Contains(t, got.stderr, "CARDINAL_UNSYNCED_EFFECTS=true")

	// The modes that do not serve send no reply.
	for _, mode := range []string{"schedule", "version"} {
		ran := runMain(opts, mods, mode)
		assert.Equal(t, host.ExitOK, ran.code, "%s: %s", mode, ran.stderr)
	}

	// Told to accept the loss, it starts.
	opts.UnsyncedEffects = true

	h, err = host.New(opts, mods...)
	require.NoError(t, err)
	require.NoError(t, h.Close())

	// So do a durable command on a journal that syncs, and a game with none on one that does not.
	for _, tc := range []struct {
		sync journal.SyncPolicy
		mods []cardinal.ModuleDef
	}{
		{journal.SyncBatch, mods},
		{journal.SyncNone, game(1, transport.Module(), vaultModule())},
	} {
		other := options(t, t.TempDir(), tc.mods)
		other.Sync = tc.sync

		started, err := host.New(other, tc.mods...)
		require.NoError(t, err)
		require.NoError(t, started.Close())
	}
}

// TestSimVersionPinFromTheEnvironment: CARDINAL_SIM_VERSION pins the simulation version as
// Options.SimVersion does, and the version mode prints the pin. It is parsed strictly: anything
// but 64 hexadecimal digits, and the zero version, which would mean "derive one", is refused,
// by New and by the modes of Main, and names the variable (review F1). Not parallel: it sets the
// environment.
func TestSimVersionPinFromTheEnvironment(t *testing.T) {
	t.Cleanup(host.ResetRegistry)

	mods, wired := combatOnly()
	host.Wire(wired.Lock, wired.Codecs...)
	host.Configure(func(o *host.Options) { o.Listen = "127.0.0.1:0" })

	t.Setenv("CARDINAL_JOURNAL_DIR", t.TempDir())

	const pin = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

	for _, text := range []string{pin, strings.ToUpper(pin)} {
		t.Setenv("CARDINAL_SIM_VERSION", text)

		opts := host.FromEnv()
		assert.Equal(t, pin, hex.EncodeToString(opts.SimVersion[:]))

		h, err := host.New(opts, mods...)
		require.NoError(t, err)
		assert.Equal(t, opts.SimVersion, h.SimVersion())
		require.NoError(t, h.Close())

		got := runMain(host.FromEnv(), mods, "version")
		require.Equal(t, host.ExitOK, got.code, got.stderr)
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
		t.Setenv("CARDINAL_SIM_VERSION", text)

		_, err := host.New(host.FromEnv(), mods...)
		require.ErrorContains(t, err, "CARDINAL_SIM_VERSION", "%q", text)

		got := runMain(host.FromEnv(), mods, "version")
		assert.Equal(t, host.ExitUsage, got.code, "%q", text)
		assert.Empty(t, got.stdout, "%q", text)
		assert.Contains(t, got.stderr, "CARDINAL_SIM_VERSION", "%q", text)
	}
}
