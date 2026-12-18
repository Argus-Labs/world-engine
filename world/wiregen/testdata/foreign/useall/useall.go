// Package useall registers no types of its own: every registration comes from foreign helpers.
package useall

import (
	"github.com/argus-labs/world-engine/world"
	"github.com/argus-labs/world-engine/world/wiregen/testdata/foreign/lib"
)

// Game implements world.Game.
type Game struct{}

// Update implements world.Game.
func (*Game) Update(*world.Context) {}

// NewGame builds the shard using a factory var, a factory function, and a helper calling a third package.
func NewGame(reg *world.Registry) *Game {
	_ = lib.Gamma(reg)
	_ = lib.Delta()(reg)
	lib.Both(reg)

	return &Game{}
}
