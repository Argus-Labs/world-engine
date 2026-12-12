package transport_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/pkg/next/cardinal/transport"
)

// protocolWindow is the window of FRAME.md's rule 2 for a client: it never sends a number 128 or
// more above that of its oldest command without a reply. The C# client and clients/golden keep it
// as a constant of their own.
const protocolWindow = 128

// sendAtTheEdge plays a client at the edge of the protocol's window on a server that remembers
// window numbers. The client sends commands 1 to 128, as many as it may have without a reply, and
// its connection drops after the shard ran them and before their replies reached it: it sends them
// all again on its next session, in order. It returns that session.
func sendAtTheEdge(t *testing.T, window int) (*harness, *client) {
	t.Helper()

	h := newHarness(t, func(o *transport.Options) { o.DedupeWindow, o.CommandRate = window, -1 })

	first := h.open("alice", h.fresh()).join()

	// The client reads nothing more: the frame that carries the replies does not reach it.
	resume := first.stall()

	for seq := uint64(1); seq <= protocolWindow; seq++ {
		first.put(seq, int64(seq))
	}

	awaitStats(t, h, func(s transport.Stats) bool { return s.Admitted == protocolWindow })
	h.tick()

	first.cancel()
	resume()
	awaitStats(t, h, func(s transport.Stats) bool { return s.Closed == 1 })

	second := h.open("alice", first.again()).join()
	require.Equal(t, first.token(), second.token(), "the same sequence space")

	for seq := uint64(1); seq <= protocolWindow; seq++ {
		second.put(seq, int64(seq))
	}

	awaitStats(t, h, func(s transport.Stats) bool { return s.Replayed+s.Stale == protocolWindow })
	second.awaitTick(h.tick())

	return h, second
}

// TestAClientAtTheEdgeOfTheWindowIsNeverExpired (review F26): a server remembers at least as many
// numbers as a client may have without a reply, so a client that keeps the window rule is never
// answered EXPIRED. Sent again after a reconnect, each of its commands is answered from memory,
// and none runs twice. A server configured to remember fewer is refused, through its options or
// through the memory it is given.
func TestAClientAtTheEdgeOfTheWindowIsNeverExpired(t *testing.T) {
	t.Parallel()

	require.Equal(t, protocolWindow, transport.MinDedupeWindow)
	require.GreaterOrEqual(t, transport.DefaultDedupeWindow, transport.MinDedupeWindow)

	h, second := sendAtTheEdge(t, transport.MinDedupeWindow)

	values := make([]int64, 0, protocolWindow)
	once := make([]uint32, 0, protocolWindow)

	for seq := uint64(1); seq <= protocolWindow; seq++ {
		requireReply(t, second, seq, codeOK)

		values = append(values, int64(seq))
		once = append(once, 1)
	}

	assert.Equal(t, once, h.runs(values...), "each command ran once")

	stats := h.srv.Stats()
	assert.Equal(t, uint64(protocolWindow), stats.Admitted)
	assert.Equal(t, uint64(protocolWindow), stats.Replayed)
	assert.Zero(t, stats.Stale)

	// One number fewer is refused, whether the options say so or the memory does.
	base := transport.Options{
		Catalog: h.catalog, Builder: h.builder, Authenticator: transport.DevAuthenticator{},
		TickRate: testTickRate,
	}

	narrow := base
	narrow.DedupeWindow = transport.MinDedupeWindow - 1

	_, err := transport.New(narrow)
	require.ErrorContains(t, err, "the dedupe window is 127 numbers")
	require.ErrorContains(t, err, "128")

	narrow.Memory = transport.NewMemory(transport.MinDedupeWindow - 1)

	_, err = transport.New(narrow)
	require.ErrorContains(t, err, "the dedupe window is 127 numbers")

	given := base
	given.Memory = transport.NewMemory(transport.MinDedupeWindow - 1)

	_, err = transport.New(given)
	require.ErrorContains(t, err, "the memory keeps 127 numbers")
}
