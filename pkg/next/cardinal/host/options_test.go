package host_test

import (
	"os"
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/pkg/next/cardinal"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/host"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/transport"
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
