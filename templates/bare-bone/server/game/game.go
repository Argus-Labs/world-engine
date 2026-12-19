// Package game defines the world. Register state and messages in New, and run one tick in Update.
//
// The wire schema of the registered types is pinned in world.lock, and wire.gen.go holds their
// codecs: run `world gen ./server/game` after changing a type, and commit what it writes.
package game

import (
	"github.com/argus-labs/world-engine/world"
	"github.com/argus-labs/world-engine/world/session"
)

// Game holds the stores and messages of the world.
type Game struct {
	Sessions session.Signals
	// Add stores and messages here, e.g.:
	// Health world.Table[Health]
}

// New registers the world's stores and messages on reg.
//
//world:game
func New(reg *world.Registry) *Game {
	return &Game{
		Sessions: session.NewSignals(reg),
		// Health: world.NewTable[Health](reg, "game.Health", world.Public),
	}
}

// Update runs once per tick.
func (*Game) Update(*world.Context) {}
