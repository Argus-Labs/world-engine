package session

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	worldv3 "github.com/argus-labs/world-engine/proto/gen/go/worldengine/world/v3"
	"github.com/argus-labs/world-engine/world"
)

func putAnswer(m *Memory, id world.Identity, space uint32, seq uint64, tick world.TickNum) {
	st := m.sender(id)
	if space > st.space {
		clear(st.ring)
		st.high, st.space = 0, space
	}

	slot := m.slot(st, seq)
	*slot = answer{seq: seq, state: answerShard, tick: tick, code: worldv3.ReplyCode_REPLY_CODE_OK}
	st.high = max(st.high, seq)
}

func TestHistoryGrowsWithoutMovingReplySlots(t *testing.T) {
	t.Parallel()

	const window = 137 // The configured window need not be a power of two.

	const id world.Identity = "p:alice"

	m := NewMemory(window)
	st := m.sender(id)
	require.Empty(t, st.ring, "a spectator has no command history")

	// A short visit uses only a fraction of the full history. The slot of a
	// number still depends on the configured window, even after wrapping.
	for seq := uint64(1); seq <= 8; seq++ {
		putAnswer(m, id, 1, seq, world.TickNum(seq))
	}

	require.Less(t, cap(st.ring), window)

	early := m.AppendEncode(nil)
	loaded := NewMemory(window)
	require.NoError(t, loaded.Restore(early))
	require.Less(t, cap(loaded.senders[id].ring), window)
	require.Equal(t, early, loaded.AppendEncode(nil))

	for _, seq := range []uint64{window, 11, window - 1, 16, 32, 9, 64, window + 1} {
		putAnswer(m, id, 1, seq, world.TickNum(seq))
	}

	require.Len(t, st.ring, window)

	for _, seq := range []uint64{window + 1, 2, 8, 9, 11, 16, 32, 64, window - 1, window} {
		require.Equal(t, seq, st.ring[seq%window].seq)
	}

	full := m.AppendEncode(nil)
	require.NoError(t, loaded.Restore(full))
	require.Equal(t, full, loaded.AppendEncode(nil))
}

func TestMemoryPoisonUnit(t *testing.T) {
	t.Parallel()

	alice := world.PlayerIdentity("alice")
	m := NewMemory(0)

	// Invalid inputs are ignored and do not create senders.
	m.Poison("", 1, 1)
	m.Poison(world.HostIdentity, 1, 1)
	m.Poison(world.ShardAddress("p", "s").Identity(), 1, 1)
	m.Poison(alice, 0, 1)
	m.Poison(alice, MaxSpace+1, 1)
	m.Poison(alice, 1, 0)
	m.Poison(alice, 1, MaxSeq+1)
	assert.Zero(t, m.Identities())

	// Seed an existing committed answer at (space=2, seq=10, tick=5).
	putAnswer(m, alice, 2, 10, 5)

	// Poisoning an older space or an already-committed seq is ignored.
	m.Poison(alice, 1, 11)
	m.Poison(alice, 2, 10)
	assert.Equal(t, uint32(2), m.senders[alice].space)
	assert.Equal(t, worldv3.ReplyCode_REPLY_CODE_OK, m.slot(m.senders[alice], 10).code)

	// Poisoning seq 11 in space 2 stores REPLY_CODE_INTERNAL with tick 0 and advances high.
	m.Poison(alice, 2, 11)
	slot := m.slot(m.senders[alice], 11)
	assert.Equal(t, uint64(11), slot.seq)
	assert.Equal(t, answerShard, slot.state)
	assert.Zero(t, slot.tick)
	assert.Equal(t, worldv3.ReplyCode_REPLY_CODE_INTERNAL, slot.code)
	assert.Equal(t, uint64(11), m.senders[alice].high)

	// Poisoned answers survive Encode/Restore round-trip.
	encoded := m.Encode()
	restored := NewMemory(0)
	require.NoError(t, restored.Restore(encoded))
	assert.Equal(t, encoded, restored.Encode())

	rSlot := restored.slot(restored.senders[alice], 11)
	assert.Equal(t, worldv3.ReplyCode_REPLY_CODE_INTERNAL, rSlot.code)
	assert.Zero(t, rSlot.tick)

	// Poisoning a newer space resets the sender's ring into that space.
	m.Poison(alice, 5, 1)
	assert.Equal(t, uint32(5), m.senders[alice].space)
	assert.Equal(t, uint64(1), m.senders[alice].high)
	assert.Equal(t, worldv3.ReplyCode_REPLY_CODE_INTERNAL, m.slot(m.senders[alice], 1).code)
}

func BenchmarkShortVisitHistory(b *testing.B) {
	const id world.Identity = "p:alice"

	m := NewMemory(0)

	b.ReportAllocs()

	for b.Loop() {
		for i := range 8 {
			putAnswer(m, id, 1, uint64(i+1), 1)
		}

		delete(m.senders, id)
	}
}
