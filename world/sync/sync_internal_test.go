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

	big := bytes.Repeat([]byte("a"), inlineMax+128)
	big2 := bytes.Repeat([]byte("b"), inlineMax+64)
	small := []byte("short")

	st := &syncState{every: 2}
	st.sent(e1, big)
	st.sent(e2, big)

	require.Len(t, st.long, 2)
	require.NotNil(t, st.long[0])
	require.NotNil(t, st.long[1])

	// Steady-state update of an oversized row reuses the backing slice.
	ptrBefore := &st.long[0][0]
	st.sent(e1, big2)
	assert.Same(t, ptrBefore, &st.long[0][0])

	// Shrinking below inlineMax releases the oversized buffer.
	st.sent(e1, small)
	assert.Nil(t, st.long[0])

	got, ok := st.value(e1)
	require.True(t, ok)
	assert.Equal(t, small, got)

	// Deleting an entity releases its oversized buffer.
	st.remove(e2)
	assert.Nil(t, st.long[1])
	assert.False(t, st.holds(e2))

	// clear() releases every remaining oversized buffer.
	st.sent(e1, big)
	require.NotNil(t, st.long[0])
	st.clear()
	assert.Nil(t, st.long[0])
	assert.False(t, st.holds(e1))
}
