// Package depot is the second package of the golden corpus's fixture shard: it declares a module
// of its own, with a command and an event, and package shapes holds its types as fields. One of
// its types has the name of a type of package shapes.
package depot

import "github.com/argus-labs/world-engine/pkg/next/cardinal"

// Jar is a component, and a struct that types of package shapes hold.
type Jar struct {
	Label string
	Grams float64
	Tags  cardinal.List[string]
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

// Restock is a command of this module.
type Restock struct {
	Jar   Jar
	Count uint32
	At    Vec
}

// Restocked is an event of this module.
type Restocked struct {
	Stock Stock
	Shelf Shelf
	At    Vec
}

// Clerk takes the module's command and sends its event, so that a shard with this module starts.
type Clerk struct {
	Restocks cardinal.Cmds[Restock]
	Done     cardinal.Emit[Restocked]
}

// Run implements the system.
func (Clerk) Run(cardinal.Tick) {}

// Module declares the depot's types.
func Module() cardinal.ModuleDef {
	return cardinal.Module("depot",
		cardinal.Component[Jar](cardinal.Public),
		cardinal.Singleton[Stock](cardinal.Public),
		cardinal.Command[Restock](),
		cardinal.Event[Restocked](),
		cardinal.System[Clerk](),
	)
}
