// Package depot is the second package of the golden corpus's fixture shard: it registers types of
// its own, with a command and an event, and package shapes holds its types as fields. One of its
// types has the name of a type of package shapes.
package depot

import "github.com/argus-labs/world-engine/world"

// Jar is a table, and a struct that types of package shapes hold.
type Jar struct {
	Label string
	Grams float64
	Tags  []string
}

// Shelf is a struct that only other types hold.
type Shelf struct {
	Jars  [2]Jar
	Level int8
}

// Stock is a registered type that is not a struct.
type Stock uint32

// Vec has the name of a type of package shapes, and other fields.
type Vec struct {
	X float32
	Y float32
	Z float32
}

// Restock is a command of this package.
type Restock struct {
	Jar   Jar
	Count uint32
	At    Vec
}

// Restocked is an event of this package.
type Restocked struct {
	Stock Stock
	Shelf Shelf
	At    Vec
}

// Depot holds the depot package's registered handles.
type Depot struct {
	Jars      world.Table[Jar]
	Stock     world.Var[Stock]
	Restocks  world.Command[Restock]
	Restocked world.Event[Restocked]
}

// New registers the depot's types on reg.
func New(reg *world.Registry) *Depot {
	return &Depot{
		Jars:      world.NewTable[Jar](reg, "depot.Jar", world.Public),
		Stock:     world.NewVar[Stock](reg, "depot.Stock", world.Public),
		Restocks:  world.NewCommand[Restock](reg, "depot.Restock"),
		Restocked: world.NewEvent[Restocked](reg, "depot.Restocked"),
	}
}
