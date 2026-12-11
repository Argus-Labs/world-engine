// Package evolve is the starting point of the generator's test of a schema that changes: the test
// copies it, generates, edits the copy and generates again.
package evolve

import "github.com/argus-labs/world-engine/pkg/world"

// Vec is a struct the components hold.
type Vec struct {
	X float64
	Y float64
}

// Health is a component.
type Health struct {
	HP    int
	Max   int
	Armor float32
}

// Position is a component.
type Position struct {
	At   Vec
	Tags world.List[string]
}

// Legacy is a component a later version removes.
type Legacy struct {
	Note string
}

// Module declares the types.
func Module() world.ModuleDef {
	return world.Module("evolve",
		world.Component[Health](world.Public),
		world.Component[Position](world.Public),
		world.Component[Legacy](world.Public),
	)
}
