// Package evolve is the starting point of the generator's test of a schema that changes: the test
// copies it, generates, edits the copy and generates again.
package evolve

import "github.com/argus-labs/world-engine/world"

// Vec is a struct the tables hold.
type Vec struct {
	X float64
	Y float64
}

// Health is a table row.
type Health struct {
	HP    int
	Max   int
	Armor float32
}

// Position is a table row.
type Position struct {
	At   Vec
	Tags []string
}

// Legacy is a table row a later version removes.
type Legacy struct {
	Note string
}

// Game holds the evolving schema.
type Game struct {
	Health   world.Table[Health]
	Position world.Table[Position]
	Legacy   world.Table[Legacy]
}

// Update implements world.Game.
func (*Game) Update(*world.Context) {}

// NewGame registers the types.
func NewGame(reg *world.Registry) *Game {
	return &Game{
		Health:   world.NewTable[Health](reg, "evolve.Health", world.Public),
		Position: world.NewTable[Position](reg, "evolve.Position", world.Public),
		Legacy:   world.NewTable[Legacy](reg, "evolve.Legacy", world.Public),
	}
}
