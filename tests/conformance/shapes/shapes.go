// Package shapes is the golden corpus's fixture shard for everything the ShatterMark example and
// the Synthetic combat module do not carry: a registered type of every kind and a field of every
// shape the wire layer has, in state, in an event and in a command, and the names a generator for
// another language trips over. Nothing in it does anything. Its tables and vars, and package
// depot's, are public, so that the client code generated for it has every one of them.
//
// Regenerate with, from the repository root:
//
//	moon run conformance:gen
package shapes

import (
	"github.com/argus-labs/world-engine/tests/conformance/shapes/depot"
	"github.com/argus-labs/world-engine/world"
	"github.com/argus-labs/world-engine/world/fixed"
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

// Leaf holds itself through a slice, through a map, and through a slice of slices.
type Leaf struct {
	Name string
	Heat Heat
	Kids []Leaf
	Mem  map[string]Leaf
	Rows [][]Leaf
}

// Scalars is a table with one field of every scalar type.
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

// Shapes is a table with one field of every shape that is not a scalar.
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
	Blob   []byte
	Grid   Grid
	Vecs   [2]Vec
	Cells  [3]Cell
	Names  [3]string
	Heats  [3]Heat
	Flags  [3]Flag
	Levels [3]Level
	Ents   [2]world.Entity

	Ints    []int32
	Longs   []int64
	Narrow  []uint16
	Wide    []uint64
	Bools   []bool
	Ratios  []Ratio
	Doubles []float64
	Strs    []string
	VecList []Vec
	Cells2  []Cell
	Leaves  []Leaf
	Jars    []depot.Jar
	Targets []world.Entity
	Hashes  []Hash
	Blobs   [][]byte
	Pairs   [][2]float32
	Nested  [][]int32
	Deep    [][][]string
	Maps    []map[string]int
	Lists   [2][]string
	Grids   [2][3]int16

	ByName  map[string]float32
	ByID    map[int16]Leaf
	ByLong  map[int64]uint32
	ByKey   map[uint64][]int64
	ByLabel map[Label][2]Vec
	ByEnt   map[world.Entity]bool
	ByLevel map[Level]Cell
	OfMaps  map[string]map[int32]bool
	OfBlobs map[string][]byte
	OfHash  map[int8]Hash
	OfEnts  map[uint32]world.Entity
}

// Measures holds fixed-point numbers in every place a number can be.
type Measures struct {
	Weight   fixed.Fixed
	Row      [3]fixed.Fixed
	Weights  []fixed.Fixed
	ByName   map[string]fixed.Fixed
	ByWeight map[fixed.Fixed]string
	Tiers    [][]fixed.Fixed
	Steps    [][2]fixed.Fixed
}

// Empty is a table with no fields.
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
	Table struct{ Rows []System }
)

// Words is a table whose fields have names a client's language reserves, or that every type
// of that language already has, and one field with the type's own name.
type Words struct {
	Class       int32
	Event       bool
	In          uint8
	Out         uint8
	Ref         string
	Params      []string
	Default     Vec
	Lock        [2]int32
	Object      map[string]int32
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

// Ticket is a timer payload: state a client never sees.
type Ticket struct {
	Dish   Label
	Due    world.TickNum
	Weight fixed.Fixed
	Extras []string
}

// Round is a var.
type Round struct {
	Number uint32
	Best   Vec
	Board  map[string]Score
	Grid   Grid
}

// Order is a small command.
type Order struct {
	Dish  Label
	Count uint16
	Notes []string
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

// Bell is an input the host injects: input a client never sees.
type Bell struct {
	Rings uint8
	At    Vec
}

// Game holds the shapes fixture's stores and messages.
type Game struct {
	Depot    *depot.Depot
	Scalars  world.Table[Scalars]
	Shapes   world.Table[Shapes]
	Measures world.Table[Measures]
	Empties  world.Table[Empty]
	Grids    world.Table[Grid]
	Leaves   world.Table[Leaf]
	Words    world.Table[Words]
	Round    world.Var[Round]
	Heat     world.Var[Heat]
	Tickets  world.Timers[Ticket]
	Orders   world.Command[Order]
	Submits  world.Command[Submit]
	Served   world.Event[Served]
	Echoes   world.Event[Echo]
	Bells    world.Input[Bell]
}

// New registers the fixture's types.
//
//world:game
func New(reg *world.Registry) *Game {
	return &Game{
		Depot:    depot.New(reg),
		Scalars:  world.NewTable[Scalars](reg, "shapes.Scalars", world.Public),
		Shapes:   world.NewTable[Shapes](reg, "shapes.Shapes", world.Public),
		Measures: world.NewTable[Measures](reg, "shapes.Measures", world.Public),
		Empties:  world.NewTable[Empty](reg, "shapes.Empty", world.Public),
		Grids:    world.NewTable[Grid](reg, "shapes.Grid", world.Public),
		Leaves:   world.NewTable[Leaf](reg, "shapes.Leaf", world.Public),
		Words:    world.NewTable[Words](reg, "shapes.Words", world.Public),
		Round:    world.NewVar[Round](reg, "shapes.Round", world.Public),
		Heat:     world.NewVar[Heat](reg, "shapes.Heat", world.Public),
		Tickets:  world.NewTimers[Ticket](reg, "shapes.Ticket"),
		Orders:   world.NewCommand[Order](reg, "shapes.Order"),
		Submits:  world.NewCommand[Submit](reg, "shapes.Submit"),
		Served:   world.NewEvent[Served](reg, "shapes.Served"),
		Echoes:   world.NewEvent[Echo](reg, "shapes.Echo"),
		Bells:    world.NewInput[Bell](reg, "shapes.Bell"),
	}
}

// Update implements world.Game.
func (*Game) Update(*world.Context) {}
