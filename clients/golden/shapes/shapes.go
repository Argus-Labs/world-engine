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
	"github.com/argus-labs/world-engine/pkg/next/cardinal"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/fixed"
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
	Kids cardinal.List[Leaf]
	Mem  cardinal.Map[string, Leaf]
	Rows cardinal.List[cardinal.List[Leaf]]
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
	E     cardinal.Entity
	Fix   fixed.Fixed
	Flag  Flag
	Score Score
	Ratio Ratio
	Heat  Heat
	Label Label
	Level Level
	Tick  cardinal.TickNum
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
	Blob   cardinal.List[byte]
	Grid   Grid
	Vecs   [2]Vec
	Cells  [3]Cell
	Names  [3]string
	Heats  [3]Heat
	Flags  [3]Flag
	Levels [3]Level
	Ents   [2]cardinal.Entity

	Ints    cardinal.List[int32]
	Longs   cardinal.List[int64]
	Narrow  cardinal.List[uint16]
	Wide    cardinal.List[uint64]
	Bools   cardinal.List[bool]
	Ratios  cardinal.List[Ratio]
	Doubles cardinal.List[float64]
	Strs    cardinal.List[string]
	VecList cardinal.List[Vec]
	Cells2  cardinal.List[Cell]
	Leaves  cardinal.List[Leaf]
	Jars    cardinal.List[depot.Jar]
	Targets cardinal.List[cardinal.Entity]
	Hashes  cardinal.List[Hash]
	Blobs   cardinal.List[cardinal.List[byte]]
	Pairs   cardinal.List[[2]float32]
	Nested  cardinal.List[cardinal.List[int32]]
	Deep    cardinal.List[cardinal.List[cardinal.List[string]]]
	Maps    cardinal.List[cardinal.Map[string, int]]
	Lists   [2]cardinal.List[string]
	Grids   [2][3]int16

	ByName  cardinal.Map[string, float32]
	ByID    cardinal.Map[int16, Leaf]
	ByLong  cardinal.Map[int64, uint32]
	ByKey   cardinal.Map[uint64, cardinal.List[int64]]
	ByLabel cardinal.Map[Label, [2]Vec]
	ByEnt   cardinal.Map[cardinal.Entity, bool]
	ByLevel cardinal.Map[Level, Cell]
	OfMaps  cardinal.Map[string, cardinal.Map[int32, bool]]
	OfBlobs cardinal.Map[string, cardinal.List[byte]]
	OfHash  cardinal.Map[int8, Hash]
	OfEnts  cardinal.Map[uint32, cardinal.Entity]
}

// Measures holds fixed-point numbers in every place a number can be.
type Measures struct {
	Weight   fixed.Fixed
	Row      [3]fixed.Fixed
	Weights  cardinal.List[fixed.Fixed]
	ByName   cardinal.Map[string, fixed.Fixed]
	ByWeight cardinal.Map[fixed.Fixed, string]
	Tiers    cardinal.List[cardinal.List[fixed.Fixed]]
	Steps    cardinal.List[[2]fixed.Fixed]
}

// Empty is a component with no fields.
type Empty struct{}

// The types below have the names of types a client's language or library already has. A field of
// type cardinal.Entity beside a type named Entity is the case that matters most.
type (
	// Entity is not cardinal.Entity.
	Entity struct {
		ID    cardinal.Entity
		Other cardinal.Entity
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
	Table struct{ Rows cardinal.List[System] }
)

// Words is a component whose fields have names a client's language reserves, or that every type
// of that language already has, and one field with the type's own name.
type Words struct {
	Class       int32
	Event       bool
	In          uint8
	Out         uint8
	Ref         string
	Params      cardinal.List[string]
	Default     Vec
	Lock        [2]int32
	Object      cardinal.Map[string, int32]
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
	Due    cardinal.TickNum
	Weight fixed.Fixed
	Extras cardinal.List[string]
}

// Round is a singleton.
type Round struct {
	Number uint32
	Best   Vec
	Board  cardinal.Map[string, Score]
	Grid   Grid
}

// Order is a small command.
type Order struct {
	Dish  Label
	Count uint16
	Notes cardinal.List[string]
	For   cardinal.Entity
}

// Submit is a command that carries every shape.
type Submit struct {
	All Everything
	Seq uint32
}

// Served is a small event.
type Served struct {
	Dish Label
	To   cardinal.Entity
	Heat Heat
	Jar  depot.Jar
}

// Echo is an event that carries every shape.
type Echo struct {
	All  Everything
	From cardinal.Entity
}

// Bell is a signal the host injects: input a client never sees.
type Bell struct {
	Rings uint8
	At    Vec
}

// Module declares the fixture's types.
func Module() cardinal.ModuleDef {
	return cardinal.Module("shapes",
		cardinal.Component[Scalars](cardinal.Public),
		cardinal.Component[Shapes](cardinal.Public),
		cardinal.Component[Measures](cardinal.Public),
		cardinal.Component[Empty](cardinal.Public),
		cardinal.Component[Grid](cardinal.Public),
		cardinal.Component[Leaf](cardinal.Public),
		cardinal.Component[Words](cardinal.Public),
		cardinal.Singleton[Round](cardinal.Public),
		cardinal.Singleton[Heat](cardinal.Public),
		cardinal.Queue[Ticket](),
		cardinal.Command[Order](),
		cardinal.Command[Submit](),
		cardinal.Event[Served](),
		cardinal.Event[Echo](),
		cardinal.Signal[Bell](cardinal.External),
		cardinal.System[Cook](),
		cardinal.System[Waiter](),
	)
}

// Cook takes every input and may send every output, so that a shard with this module starts.
type Cook struct {
	Orders  cardinal.Cmds[Order]
	Submits cardinal.Cmds[Submit]
	Bells   cardinal.Recv[Bell]
	Served  cardinal.Emit[Served]
	Echoes  cardinal.Emit[Echo]
	Tickets cardinal.Push[Ticket]
}

// Run implements the system.
func (Cook) Run(cardinal.Tick) {}

// Waiter holds the tickets without taking any.
type Waiter struct {
	Tickets cardinal.Drain[Ticket]
}

// Run implements the system.
func (Waiter) Run(cardinal.Tick) {}
