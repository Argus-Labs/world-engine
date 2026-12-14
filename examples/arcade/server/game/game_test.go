package game_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/examples/arcade/server/game"
	"github.com/argus-labs/world-engine/world/session"
	"github.com/argus-labs/world-engine/world/worldtest"
)

func TestSwitchGamesOnOneConnection(t *testing.T) {
	t.Parallel()

	w := worldtest.New(t, game.Definition())
	lee := w.Player("lee")
	worldtest.SendSignal(w, session.Connected{Identity: lee})

	play := w.Send(lee, game.Play{Puzzle: true})
	w.Tick()
	require.NoError(t, play.Err())

	player := worldtest.GetSingleton[session.Roster](w).Entity(lee)
	tap := w.Send(lee, game.Tap{Cell: 4})
	w.Tick()
	require.NoError(t, tap.Err())

	board, ok := worldtest.Get[game.Garden](w, player)
	require.True(t, ok)
	require.Equal(t, uint32(1), board.Moves)

	// A late tap from the old screen fails independently of the new game.
	fly := w.Send(lee, game.Play{})
	late := w.Send(lee, game.Tap{Cell: 4})
	turn := w.Send(lee, game.Steer{Direction: -1})
	w.Tick()
	require.NoError(t, fly.Err())
	require.ErrorContains(t, late.Err(), "start a garden first")
	require.NoError(t, turn.Err())

	require.False(t, worldtest.Has[game.Garden](w, player))
	flight, ok := worldtest.Get[game.Flight](w, player)
	require.True(t, ok)
	require.Equal(t, int32(-1), flight.Lane)
}
