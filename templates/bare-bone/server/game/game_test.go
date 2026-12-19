package game_test

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/argus-labs/world-engine/templates/bare-bone/server/game"
	"github.com/argus-labs/world-engine/world"
	"github.com/argus-labs/world-engine/world/worldtest"
)

func TestBareBoneTicks(t *testing.T) {
	t.Parallel()

	h := worldtest.New(t, game.New)
	h.TickN(5)

	assert.Equal(t, world.TickNum(5), h.World().TickNum())
}
