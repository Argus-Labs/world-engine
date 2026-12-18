// Package physicsgame is a shard that integrates the framework's physics.NewSpace constructor.
package physicsgame

import (
	"github.com/argus-labs/world-engine/world"
	"github.com/argus-labs/world-engine/world/physics"
)

// Score counts ticks simulated.
type Score struct {
	Ticks uint64
}

// Game holds the physics space and score var.
type Game struct {
	Space *physics.Space
	Score world.Var[Score]
}

// Update implements world.Game.
func (g *Game) Update(ctx *world.Context) {
	g.Space.Step(ctx)

	cur := g.Score.Get()
	cur.Ticks++
	g.Score.Set(cur)
}

// NewGame builds the shard with private physics motion by default.
func NewGame(reg *world.Registry) *Game {
	return &Game{
		Space: physics.NewSpace(reg, physics.WithGravity(physics.Vec2{Y: -10})),
		Score: world.NewVar[Score](reg, "physicsgame.Score", world.Public),
	}
}
