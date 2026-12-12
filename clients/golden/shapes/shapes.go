// Package shapes is the golden corpus's fixture shard for everything the ShatterMark example and
// the Synthetic combat module do not carry: a registered type of every kind and a field of every
// shape the wire layer has, in state, in an event and in a command, and the names a generator for
// another language trips over. Nothing in it does anything: its systems only make the shard
// start. Its components and singletons, and package depot's, are public, so that the client
// code generated for it has every one of them.
//
// Regenerate with, from the repository root:
//
//	moon run client-csharp:gen
package shapes

import (
	"github.com/argus-labs/world-engine/clients/golden/shapes/depot"
	"github.com/argus-labs/world-engine/pkg/world"
	"github.com/argus-labs/world-engine/pkg/world/fixed"
)

// Named scalars and arrays. On the wire each travels as its underlying type.
type (
	Flag  bool
	Score int64
	Ratio float32
	Label string
	Level uint8
	Hash  [8]byte
	// Heat is also registered on its own: a registered type that is a scalar.
	Heat float64
	// Grid is also registered on its own: a registered type that is an array.
	Grid [4]int32
)

// Vec is the smallest struct with floats.
type Vec struct {
	X float64
	Y float64
}

// Cell is a struct of narrow integers.
type Cell struct {
	Col int16
	Row int16
	On  bool
}

// Leaf holds itself through a List, through a Map, and through a List of Lists.
type Leaf struct {
	Name string
	Heat Heat
	Kids world.List[Leaf]
	Mem  world.Map[string, Leaf]
	Rows world.List[world.List[Leaf]]
}

// Scalars is a component with one field of every scalar type.
type Scalars struct {
	B     bool
	I     int
	I8    int8
	I16   int16
	I32   int32
	I64   int64
	U     uint
	U8    uint8
	U16   uint16
	U32   uint32
	U64   uint64
	F32   float32
	F64   float64
	S     string
	E     world.Entity
	Fix   fixed.Fixed
	Flag  Flag
	Score Score
	Ratio Ratio
	Heat  Heat
	Label Label
	Level Level
	Tick  world.TickNum
}

// Shapes is a component with one field of every shape that is not a scalar.
type Shapes struct {
	Vec    Vec
	Cell   Cell
	Leaf   Leaf
	Jar    depot.Jar
	Shelf  depot.Shelf
	Stock  depot.Stock
	Far    depot.Vec
	Hash   Hash
	Raw    [5]byte
	Blob   world.List[byte]
	Grid   Grid
	Vecs   [2]Vec
	Cells  [3]Cell
	Names  [3]string
	Heats  [3]Heat
	Flags  [3]Flag
	Levels [3]Level
	Ents   [2]world.Entity

	Ints    world.List[int32]
	Longs   world.List[int64]
	Narrow  world.List[uint16]
	Wide    world.List[uint64]
	Bools   world.List[bool]
	Ratios  world.List[Ratio]
	Doubles world.List[float64]
	Strs    world.List[string]
	VecList world.List[Vec]
	Cells2  world.List[Cell]
	Leaves  world.List[Leaf]
	Jars    world.List[depot.Jar]
	Targets world.List[world.Entity]
	Hashes  world.List[Hash]
	Blobs   world.List[world.List[byte]]
	Pairs   world.List[[2]float32]
	Nested  world.List[world.List[int32]]
	Deep    world.List[world.List[world.List[string]]]
	Maps    world.List[world.Map[string, int]]
	Lists   [2]world.List[string]
	Grids   [2][3]int16

	ByName  world.Map[string, float32]
	ByID    world.Map[int16, Leaf]
	ByLong  world.Map[int64, uint32]
	ByKey   world.Map[uint64, world.List[int64]]
	ByLabel world.Map[Label, [2]Vec]
	ByEnt   world.Map[world.Entity, bool]
	ByLevel world.Map[Level, Cell]
	OfMaps  world.Map[string, world.Map[int32, bool]]
	OfBlobs world.Map[string, world.List[byte]]
	OfHash  world.Map[int8, Hash]
	OfEnts  world.Map[uint32, world.Entity]
}

// Measures holds fixed-point numbers in every place a number can be.
type Measures struct {
	Weight   fixed.Fixed
	Row      [3]fixed.Fixed
	Weights  world.List[fixed.Fixed]
	ByName   world.Map[string, fixed.Fixed]
	ByWeight world.Map[fixed.Fixed, string]
	Tiers    world.List[world.List[fixed.Fixed]]
	Steps    world.List[[2]fixed.Fixed]
}

// Empty is a component with no fields.
type Empty struct{}

// The types below have the names of types a client's language or library already has. A field of
// type world.Entity beside a type named Entity is the case that matters most.
type (
	// Entity is not world.Entity.
	Entity struct {
		ID    world.Entity
		Other world.Entity
	}
	// Result is what a client's library calls the outcome of a command.
	Result struct {
		Ok   bool
		Code int32
	}
	// Action is a delegate type of .NET.
	Action struct{ Result Result }
	// Task is what a client's library returns for a command.
	Task struct{ Action Action }
	// System is the root namespace of .NET.
	System struct {
		Task   Task
		Entity Entity
	}
	// Table is what a client's library keeps rows in.
	Table struct{ Rows world.List[System] }
)

// Words is a component whose fields have names a client's language reserves, or that every type
// of that language already has, and one field with the type's own name.
type Words struct {
	Class       int32
	Event       bool
	In          uint8
	Out         uint8
	Ref         string
	Params      world.List[string]
	Default     Vec
	Lock        [2]int32
	Object      world.Map[string, int32]
	String      string
	Namespace   Label
	Words       bool
	Equals      bool
	GetHashCode int32
	ToString    string
	GetType     uint8
	ID          uint32
	HTTPCode    int32
	Value       int64
	Table       Table
}

// Everything holds every other type, so that one command and one event carry every shape.
type Everything struct {
	Scalars  Scalars
	Shapes   Shapes
	Measures Measures
	Words    Words
	Empty    Empty
	Heat     Heat
	Grid     Grid
}

// Ticket is an item of a queue: state a client never sees.
type Ticket struct {
	Dish   Label
	Due    world.TickNum
	Weight fixed.Fixed
	Extras world.List[string]
}

// Round is a singleton.
type Round struct {
	Number uint32
	Best   Vec
	Board  world.Map[string, Score]
	Grid   Grid
}

// Order is a small command.
type Order struct {
	Dish  Label
	Count uint16
	Notes world.List[string]
	For   world.Entity
}

// Submit is a command that carries every shape.
type Submit struct {
	All Everything
	Seq uint32
}

// Served is a small event.
type Served struct {
	Dish Label
	To   world.Entity
	Heat Heat
	Jar  depot.Jar
}

// Echo is an event that carries every shape.
type Echo struct {
	All  Everything
	From world.Entity
}

// Bell is a signal the host injects: input a client never sees.
type Bell struct {
	Rings uint8
	At    Vec
}

// Module declares the fixture's types.
func Module() world.ModuleDef {
	return world.Module("shapes",
		world.Component[Scalars](world.Public),
		world.Component[Shapes](world.Public),
		world.Component[Measures](world.Public),
		world.Component[Empty](world.Public),
		world.Component[Grid](world.Public),
		world.Component[Leaf](world.Public),
		world.Component[Words](world.Public),
		world.Singleton[Round](world.Public),
		world.Singleton[Heat](world.Public),
		world.Queue[Ticket](),
		world.Command[Order](),
		world.Command[Submit](),
		world.Event[Served](),
		world.Event[Echo](),
		world.Signal[Bell](world.External),
		world.System[Cook](),
		world.System[Waiter](),
	)
}

// Cook takes every input and may send every output, so that a shard with this module starts.
type Cook struct {
	Orders  world.Cmds[Order]
	Submits world.Cmds[Submit]
	Bells   world.Recv[Bell]
	Served  world.Emit[Served]
	Echoes  world.Emit[Echo]
	Tickets world.Push[Ticket]
}

// Run implements the system.
func (Cook) Run(world.Tick) {}

// Waiter holds the tickets without taking any.
type Waiter struct {
	Tickets world.Drain[Ticket]
}

// Run implements the system.
func (Waiter) Run(world.Tick) {}
