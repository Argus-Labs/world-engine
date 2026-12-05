// Package pantry is the second package of the generator's fixture shard: it declares a module of
// its own, and package kitchen holds its types as fields.
package pantry

import "github.com/argus-labs/world-engine/pkg/next/cardinal"

// Jar is a component, and a struct that types of package kitchen hold.
type Jar struct {
	Label string
	Grams float64
	Tags  cardinal.List[string]
}

// Shelf is a struct that only types of another package hold.
type Shelf struct {
	Jars  [2]Jar
	Level int8
}

// Stock is a registered type that is not a struct.
type Stock uint32

// Module declares the pantry's types.
func Module() cardinal.ModuleDef {
	return cardinal.Module("pantry",
		cardinal.Component[Jar](),
		cardinal.Singleton[Stock](),
	)
}
