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

	w := worldtest.New(t, world.MakeFactory(game.New), worldtest.WithConnectInputs(
		func(id world.Identity) any { return session.Connected{Identity: id} },
		func(id world.Identity) any { return session.Disconnected{Identity: id} },
	))
	g := worldtest.Game[*game.Game](w)

	lee := w.Connect("lee")
	require.True(t, w.SendAndTick(lee, game.Play{Puzzle: true}).OK())

	player := g.Roster.Entity(lee)
	require.True(t, w.SendAndTick(lee, game.Tap{Cell: 4}).OK())

	board, ok := g.Gardens.Get(player)
	require.True(t, ok)
	require.Equal(t, uint32(1), board.Moves)

	// A late tap from the old screen fails independently of the new game.
	fly := w.Send(lee, game.Play{})
	late := w.Send(lee, game.Tap{Cell: 4})
	turn := w.Send(lee, game.Steer{Direction: -1})
	w.Tick()
	require.True(t, fly.Reply().OK())
	require.Equal(t, world.CodeRejected, late.Reply().Code)
	require.Contains(t, late.Reply().Message, "start a garden first")
	require.True(t, turn.Reply().OK())

	require.False(t, g.Gardens.Has(player))

	flight, ok := g.Flights.Get(player)
	require.True(t, ok)
	require.Equal(t, int32(-1), flight.Lane)
}
