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

	w := worldtest.New(t, world.MakeFactory(game.New), worldtest.WithConnectInputs(
		func(id world.Identity) any { return session.Connected{Identity: id} },
		func(id world.Identity) any { return session.Disconnected{Identity: id} },
	))
	g := worldtest.Game[*game.Game](w)

	left, right, next := w.Connect("left"), w.Connect("right"), w.Connect("next")

	a, b := w.Send(left, game.Join{}), w.Send(right, game.Join{})
	w.Tick()
	require.True(t, a.Reply().OK())
	require.True(t, b.Reply().OK())

	root := g.Roster.Entity(left)
	require.True(t, w.SendAndTick(left, game.Move{Direction: 1}).OK())

	w.Disconnect(left)

	rejected := w.SendAndTick(next, game.Join{})
	require.Equal(t, world.CodeRejected, rejected.Code)
	require.Contains(t, rejected.Message, "both seats taken")

	// Returning before the deadline restores the same racer and position.
	w.Connect("left")
	w.Tick()
	require.Equal(t, root, g.Roster.Entity(left))

	racer, ok := g.Racers.Get(root)
	require.True(t, ok)
	require.Equal(t, int32(-2), racer.X)

	// Advance the manual clock to the exact boundary. No sleeping required.
	w.Disconnect(left)
	w.Tick()
	w.TickN(5*world.DefaultTickRate - 1)
	require.True(t, g.Racers.Has(root))
	require.True(t, w.SendAndTick(next, game.Join{}).OK())
	require.False(t, g.Racers.Has(root))
}
