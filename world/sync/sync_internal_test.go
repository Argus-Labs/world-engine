package sync

import (
	"bytes"
	"testing"

	"github.com/argus-labs/world-engine/world"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSyncStateReleasesLongBuffersOnDeleteShrinkAndClear(t *testing.T) {
	t.Parallel()

	e1 := world.EntityFromSlot(0, 1)
	e2 := world.EntityFromSlot(1, 1)

	medium := bytes.Repeat([]byte("a"), inlineMax+128)
	medium2 := bytes.Repeat([]byte("b"), inlineMax+64)
	oversized := bytes.Repeat([]byte("x"), maxRetainedLongBuf+1)
	small := []byte("short")

	st := &syncState{every: 2}
	st.sent(e1, medium)
	st.sent(e2, medium)

	require.Len(t, st.long, 2)
	require.NotNil(t, st.long[0])
	require.NotNil(t, st.long[1])

	// Steady-state update of a long row reuses the backing slice.
	ptrBefore := &st.long[0][0]
	st.sent(e1, medium2)
	assert.Same(t, ptrBefore, &st.long[0][0])

	// Shrinking a moderately sized row below inlineMax retains the backing slice for reuse.
	st.sent(e1, small)
	require.NotNil(t, st.long[0])
	st.sent(e1, medium2)
	assert.Same(t, ptrBefore, &st.long[0][0])

	// Shrinking an oversized (> maxRetainedLongBuf) row below inlineMax releases its buffer.
	st.sent(e1, oversized)
	require.Greater(t, cap(st.long[0]), maxRetainedLongBuf)
	st.sent(e1, small)
	assert.Nil(t, st.long[0])

	got, ok := st.value(e1)
	require.True(t, ok)
	assert.Equal(t, small, got)

	// Deleting an entity releases its long buffer unconditionally, even when <= maxRetainedLongBuf.
	st.remove(e2)
	assert.Nil(t, st.long[1])
	assert.False(t, st.holds(e2))

	// clear() releases every remaining long buffer unconditionally (e.g. on resync).
	st.sent(e1, medium)
	require.NotNil(t, st.long[0])
	st.clear()
	assert.Nil(t, st.long[0])
	assert.False(t, st.holds(e1))
}

func TestSyncStateOscillationAroundInlineMaxDoesNotAllocate(t *testing.T) {
	const rows = 256

	st := &syncState{every: 2}
	lo := bytes.Repeat([]byte("a"), inlineMax)
	hi := bytes.Repeat([]byte("b"), inlineMax+1)

	for i := range uint32(rows) {
		st.sent(world.EntityFromSlot(i, 1), hi)
	}

	// Warm the inline buffer stride before measuring steady-state oscillation.
	for i := range uint32(rows) {
		st.sent(world.EntityFromSlot(i, 1), lo)
	}

	allocs := testing.AllocsPerRun(50, func() {
		for i := range uint32(rows) {
			st.sent(world.EntityFromSlot(i, 1), hi)
		}

		for i := range uint32(rows) {
			st.sent(world.EntityFromSlot(i, 1), lo)
		}
	})

	require.Zero(t, allocs, "oscillating across inlineMax must not reallocate")
}
