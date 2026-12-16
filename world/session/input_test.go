package session_test

import (
	"math"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/world"
	"github.com/argus-labs/world-engine/world/session"
)

func TestInputsAcknowledgeOnlyConsumedStepsAcrossResendsAndStalls(t *testing.T) {
	t.Parallel()

	var (
		c    session.InputCursor
		seen []int
	)

	send := func(tick world.TickNum, first uint32, steps ...int) {
		t.Helper()

		err := session.ApplyInputs(
			world.Tick{Number: tick},
			&c,
			3,
			first,
			world.ListOf(steps...),
			func(n int) { seen = append(seen, n) },
		)
		require.NoError(t, err)
	}
	send(4, 1, 4, 5)
	send(4, 1, 4, 5, 0, 7)
	send(4, 4, 7)
	require.Equal(t, []int{4, 5, 0}, seen)
	require.Equal(t, uint32(3), c.Through)
	send(5, 2, 5, 0, 7, 8)
	require.Equal(t, uint32(4), c.Through)
	send(1000, 77, 9, 10, 11, 12)
	send(1000, 80, 12)
	require.Equal(t, []int{4, 5, 0, 7, 9, 10, 11}, seen)
	send(1001, 80, 12)
	require.Equal(t, uint32(80), c.Through)
	require.Equal(t, []int{4, 5, 0, 7, 9, 10, 11, 12}, seen)
}

func TestInputsRejectMalformedBatchesBeforeMoving(t *testing.T) {
	t.Parallel()

	var c session.InputCursor

	send := func(first uint32, n int) error {
		return session.ApplyInputs(
			world.Tick{},
			&c,
			12,
			first,
			world.ListOf(make([]int, n)...),
			func(int) { t.Fatal("unexpected step") },
		)
	}
	require.Error(t, send(0, 1))
	require.Error(t, send(1, 0))
	require.Error(t, send(1, 129))
	require.Error(t, send(math.MaxUint32, 2))
	require.Zero(t, c)
}
