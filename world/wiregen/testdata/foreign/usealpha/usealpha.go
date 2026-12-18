// Package usealpha is a game that registers its own table and calls lib.NewAlpha.
package usealpha

import (
	"github.com/argus-labs/world-engine/world"
	"github.com/argus-labs/world-engine/world/wiregen/testdata/foreign/lib"
)

// Own is the game's own table.
type Own struct {
	N int32
}

// Game implements world.Game.
type Game struct{}

// Update implements world.Game.
func (*Game) Update(*world.Context) {}

// NewGame builds the shard.
func NewGame(reg *world.Registry) *Game {
	world.NewTable[Own](reg, "usealpha.Own")
	lib.NewAlpha(reg)

	return &Game{}
}
