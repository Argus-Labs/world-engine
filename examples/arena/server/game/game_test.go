package game_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/examples/arena/server/game"
	"github.com/argus-labs/world-engine/world"
	"github.com/argus-labs/world-engine/world/session"
	"github.com/argus-labs/world-engine/world/worldtest"
)

func TestReconnectKeepsASeatUntilGraceExpires(t *testing.T) {
	t.Parallel()

	w := worldtest.New(t, game.Definition())

	left, right, next := w.Player("left"), w.Player("right"), w.Player("next")
	for _, id := range []world.Identity{left, right, next} {
		worldtest.SendSignal(w, session.Connected{Identity: id})
	}

	a, b := w.Send(left, game.Join{}), w.Send(right, game.Join{})
	w.Tick()
	require.NoError(t, a.Err())
	require.NoError(t, b.Err())

	root := worldtest.GetSingleton[session.Roster](w).Entity(left)
	move := w.Send(left, game.Move{Direction: 1})
	w.Tick()
	require.NoError(t, move.Err())

	worldtest.SendSignal(w, session.Disconnected{Identity: left})
	blocked := w.Send(next, game.Join{})
	w.Tick()
	require.ErrorContains(t, blocked.Err(), "both seats taken")

	// Returning before the deadline restores the same racer and position.
	worldtest.SendSignal(w, session.Connected{Identity: left})
	w.Tick()
	require.Equal(t, root, worldtest.GetSingleton[session.Roster](w).Entity(left))
	racer, ok := worldtest.Get[game.Racer](w, root)
	require.True(t, ok)
	require.Equal(t, int32(-2), racer.X)

	// Advance the manual clock to the exact boundary. No sleeping required.
	worldtest.SendSignal(w, session.Disconnected{Identity: left})
	w.Tick()
	w.TickN(5*world.DefaultTickRate - 1)
	require.True(t, w.Alive(root))
	join := w.Send(next, game.Join{})
	w.Tick()
	require.NoError(t, join.Err())
	require.False(t, w.Alive(root))
}
