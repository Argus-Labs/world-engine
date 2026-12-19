package game_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/templates/bare-bone/server/game"
	"github.com/argus-labs/world-engine/world"
	"github.com/argus-labs/world-engine/world/worldtest"
)

// TestLockMatchesTheGame is the host's boot check: the types the game registers are the ones
// world.lock pins, and the generated codecs were generated from that lock. It fails when a
// type changed and `world gen` was not run.
func TestLockMatchesTheGame(t *testing.T) {
	t.Parallel()

	w, err := world.NewDefinition(game.Definition())
	require.NoError(t, err)
	t.Cleanup(func() { _ = w.Close() })

	_, err = game.WireCatalog(w.Schema())
	require.NoError(t, err, "run `world gen ./server/game` and commit what it writes")
}

// TestTheWorldTicks runs the game in a test world, which is where a game test starts:
// seed state, send commands, tick, and read back.
func TestTheWorldTicks(t *testing.T) {
	t.Parallel()

	w := worldtest.New(t, world.MakeFactory(game.New))
	w.TickN(3)

	assert.Equal(t, world.TickNum(3), w.TickNum())
}
