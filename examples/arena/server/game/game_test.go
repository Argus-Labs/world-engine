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

	h := worldtest.New(t, game.New)
	g := h.Game()
	left, right, next := h.Player("left"), h.Player("right"), h.Player("next")

	h.Inject(session.Connected{Player: left})
	h.Inject(session.Connected{Player: right})
	h.Inject(session.Connected{Player: next})
	h.Send(left, game.Join{})
	h.Send(right, game.Join{})
	res := h.Tick()
	require.True(t, res.Replies[0].OK())
	require.True(t, res.Replies[1].OK())

	root, ok := g.Roster.ID(left)
	require.True(t, ok)

	h.Send(left, game.Move{Direction: 1})
	require.True(t, h.Tick().Replies[0].OK())

	h.Inject(session.Disconnected{Player: left})
	h.Send(next, game.Join{})
	res = h.Tick()
	require.Equal(t, world.ReplyRejected, res.Replies[0].Code)
	require.Contains(t, res.Replies[0].Message, "both seats taken")

	// Returning before the deadline restores the same racer and position.
	h.Inject(session.Connected{Player: left})
	h.Tick()

	rejoined, _ := g.Roster.ID(left)
	require.Equal(t, root, rejoined)

	racer, ok := g.Racers.Get(root)
	require.True(t, ok)
	require.Equal(t, int32(-2), racer.X)

	// Advance the manual clock to the exact boundary. No sleeping required.
	h.Inject(session.Disconnected{Player: left})
	h.Tick()
	h.TickN(5*world.DefaultTickRate - 1)
	require.True(t, g.Racers.Has(root))

	h.Send(next, game.Join{})
	require.True(t, h.Tick().Replies[0].OK())
	require.False(t, g.Racers.Has(root))
}
