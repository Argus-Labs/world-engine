package game_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/examples/arcade/server/game"
	"github.com/argus-labs/world-engine/world"
	"github.com/argus-labs/world-engine/world/session"
	"github.com/argus-labs/world-engine/world/worldtest"
)

func TestSwitchGamesOnOneConnection(t *testing.T) {
	t.Parallel()

	h := worldtest.New(t, game.New)
	g := h.Game()
	lee := h.Player("lee")

	h.Inject(session.Connected{Player: lee})
	h.Send(lee, game.Play{Puzzle: true})
	res := h.Tick()
	require.True(t, res.Replies[0].OK())

	h.Send(lee, game.Tap{Cell: 4})
	res = h.Tick()
	require.True(t, res.Replies[0].OK())

	board, ok := g.Gardens.Get(lee)
	require.True(t, ok)
	require.Equal(t, uint32(1), board.Moves)

	// A late tap from the old screen fails independently of the new game.
	h.Send(lee, game.Play{})
	h.Send(lee, game.Tap{Cell: 4})
	h.Send(lee, game.Steer{Direction: -1})
	res = h.Tick()
	require.Len(t, res.Replies, 3)
	require.True(t, res.Replies[0].OK())
	require.Equal(t, world.ReplyRejected, res.Replies[1].Code)
	require.Contains(t, res.Replies[1].Message, "start a garden first")
	require.True(t, res.Replies[2].OK())

	require.False(t, g.Gardens.Has(lee))

	flight, ok := g.Flights.Get(lee)
	require.True(t, ok)
	require.Equal(t, int32(-1), flight.Lane)
}
