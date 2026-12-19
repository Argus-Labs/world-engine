// Package game defines a minimal Slim v4 world. Register state and messages in New, and run one
// tick in Update.
package game

import (
	"github.com/argus-labs/world-engine/world"
	"github.com/argus-labs/world-engine/world/session"
)

// Game holds the stores and messages of the world.
type Game struct {
	Sessions session.Signals
	// Add synced stores and messages here, e.g.:
	// Health world.SyncMap[world.ID, Health]
}

// New registers the world's stores and messages on reg.
func New(reg *world.Registry) *Game {
	return &Game{
		Sessions: session.NewSignals(reg),
		// Health: world.NewSyncMap[world.ID, Health](reg, "game.Health"),
	}
}

// Update runs once per tick.
func (*Game) Update(*world.Context) {}
