// Package pantry is the second package of the generator's fixture shard: it registers private
// stores of its own, and package kitchen holds its types as fields.
package pantry

import "github.com/argus-labs/world-engine/world"

// Jar is a table row type, and a struct that types of package kitchen hold.
type Jar struct {
	Label string
	Grams float64
	Tags  []string
}

// Shelf is a struct that only types of another package hold.
type Shelf struct {
	Jars  [2]Jar
	Level int8
}

// Stock is a registered type that is not a struct.
type Stock uint32

// Pantry holds pantry's registered handles.
type Pantry struct {
	Jars  world.Table[Jar]
	Stock world.Var[Stock]
}

// New registers the pantry's stores on reg.
func New(reg *world.Registry) *Pantry {
	return &Pantry{
		Jars:  world.NewTable[Jar](reg, "pantry.Jar"),
		Stock: world.NewVar[Stock](reg, "pantry.Stock"),
	}
}
