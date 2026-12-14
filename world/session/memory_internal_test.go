package session

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/world"
)

func TestHistoryGrowsWithoutMovingReplySlots(t *testing.T) {
	t.Parallel()

	const window = 137 // The configured window need not be a power of two.

	const id world.Identity = "alice"

	m := NewMemory(window)
	st := m.sender(id)
	require.Empty(t, st.ring, "a spectator has no command history")

	// A short visit uses only a fraction of the full history. The slot of a
	// number still depends on the configured window, even after wrapping.
	record := func(seq uint64) {
		m.record(world.TickNum(seq), []world.Reply{{Sender: id, Seq: seal(1, seq), Code: world.CodeOK}})
	}

	for seq := uint64(1); seq <= 8; seq++ {
		record(seq)
	}

	require.Less(t, cap(st.ring), window)

	early := m.AppendSnapshot(nil, nil)
	loaded := NewMemory(window)
	require.NoError(t, loaded.Restore(early))
	require.Less(t, cap(loaded.senders[id].ring), window)
	require.Equal(t, early, loaded.AppendSnapshot(nil, nil))

	for _, seq := range []uint64{window, 11, window - 1, 16, 32, 9, 64, window + 1} {
		record(seq)
	}

	require.Len(t, st.ring, window)

	for _, seq := range []uint64{window + 1, 2, 8, 9, 11, 16, 32, 64, window - 1, window} {
		require.Equal(t, seq, st.ring[seq%window].seq)
	}

	full := m.AppendSnapshot(nil, nil)
	require.NoError(t, loaded.Restore(full))
	require.Equal(t, full, loaded.AppendSnapshot(nil, nil))
}

func BenchmarkShortVisitHistory(b *testing.B) {
	const id world.Identity = "alice"

	replies := make([]world.Reply, 8)
	for i := range replies {
		replies[i] = world.Reply{Sender: id, Seq: seal(1, uint64(i+1)), Code: world.CodeOK}
	}

	m := NewMemory(0)

	b.ReportAllocs()

	for b.Loop() {
		m.record(1, replies)
		delete(m.senders, id)
	}
}
