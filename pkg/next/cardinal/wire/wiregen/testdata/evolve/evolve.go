// Package evolve is the starting point of the generator's test of a schema that changes: the test
// copies it, generates, edits the copy and generates again.
package evolve

import "github.com/argus-labs/world-engine/pkg/next/cardinal"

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
	Tags cardinal.List[string]
}

// Legacy is a component a later version removes.
type Legacy struct {
	Note string
}

// Module declares the types.
func Module() cardinal.ModuleDef {
	return cardinal.Module("evolve",
		cardinal.Component[Health](cardinal.Public),
		cardinal.Component[Position](cardinal.Public),
		cardinal.Component[Legacy](cardinal.Public),
	)
}
