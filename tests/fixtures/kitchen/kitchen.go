// Package kitchen is the generator's fixture: a shard whose registered types take every shape the
// wire layer carries. Its generated files are checked in. Its tables and vars are public, so that
// the .proto file for clients has every shape too. Package pantry's are private; they stay in that
// file because the kitchen's types hold them.
//
// Regenerate with, from the repository root:
//
//	go run ./cli/cmd/world gen ./tests/fixtures/kitchen ./tests/fixtures/kitchen/pantry
package kitchen

import (
	"strconv"

	"github.com/argus-labs/world-engine/tests/fixtures/kitchen/pantry"
	"github.com/argus-labs/world-engine/world"
	"github.com/argus-labs/world-engine/world/fixed"
)

// Named scalars and arrays. On the wire each travels as its underlying type.
type (
	Flag  bool
	Score int64
	Ratio float32
	Heat  float64
	Label string
	Level uint8
	Hash  [8]byte
	// Grid is also registered on its own: a registered type that is not a struct.
	Grid [4]int32
)

// Vec holds floats, so == is not its equality.
type Vec struct {
	X float64
	Y float64
}

// Cell holds no float and nothing == cannot compare.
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
	Jar    pantry.Jar
	Shelf  pantry.Shelf
	Stock  pantry.Stock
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
	Wide    []uint64
	Bools   []bool
	Ratios  []Ratio
	Doubles []float64
	Strs    []string
	VecList []Vec
	Cells2  []Cell
	Leaves  []Leaf
	Jars    []pantry.Jar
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
	ByKey   map[uint64][]int64
	ByLabel map[Label][2]Vec
	ByEnt   map[world.Entity]bool
	ByLevel map[Level]Cell
	OfMaps  map[string]map[int32]bool
	OfBlobs map[string][]byte
	OfHash  map[int8]Hash
}

// Empty is a table with no fields.
type Empty struct{}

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

// Ticket is a timer payload.
type Ticket struct {
	Dish   Label
	Due    world.TickNum
	Weight fixed.Fixed
	Extras []string
}

// Parcel is a message to another shard: the message type of an outbox.
type Parcel struct {
	Dish   Label
	Count  uint16
	At     Vec
	Weight fixed.Fixed
	For    world.Entity
	Notes  []string
}

// Round is a var.
type Round struct {
	Number uint32
	Best   Vec
	Board  map[string]Score
}

// Order is a command.
type Order struct {
	Dish  Label
	Count uint16
	Notes []string
	For   world.Entity
}

// Served is an event.
type Served struct {
	Dish Label
	To   world.Entity
	Heat Heat
	Jar  pantry.Jar
}

// Bell is an input the host injects.
type Bell struct {
	Rings uint8
	At    Vec
}

// Game holds the kitchen shard's stores and messages.
type Game struct {
	Pantry   *pantry.Pantry
	Scalars  world.Table[Scalars]
	Shapes   world.Table[Shapes]
	Empties  world.Table[Empty]
	Grids    world.Table[Grid]
	Leaves   world.Table[Leaf]
	Measures world.Table[Measures]
	Round    world.Var[Round]
	Heat     world.Var[Heat]
	Tickets  world.Timers[Ticket]
	Parcels  world.Outbox[Parcel]
	Orders   world.Command[Order]
	Served   world.Event[Served]
	Bells    world.Input[Bell]
}

// New registers the kitchen shard's schema.
//
//world:game
func New(reg *world.Registry) *Game {
	return &Game{
		Pantry:   pantry.New(reg),
		Scalars:  world.NewTable[Scalars](reg, "kitchen.Scalars", world.Public),
		Shapes:   world.NewTable[Shapes](reg, "kitchen.Shapes", world.Public),
		Empties:  world.NewTable[Empty](reg, "kitchen.Empty", world.Public),
		Grids:    world.NewTable[Grid](reg, "kitchen.Grid", world.Public),
		Leaves:   world.NewTable[Leaf](reg, "kitchen.Leaf", world.Public),
		Measures: world.NewTable[Measures](reg, "kitchen.Measures", world.Public),
		Round:    world.NewVar[Round](reg, "kitchen.Round", world.Public),
		Heat:     world.NewVar[Heat](reg, "kitchen.Heat", world.Public),
		Tickets:  world.NewTimers[Ticket](reg, "kitchen.Ticket"),
		Parcels:  world.NewOutbox[Parcel](reg, "kitchen.Parcel"),
		Orders:   world.NewCommand[Order](reg, "kitchen.Order"),
		Served:   world.NewEvent[Served](reg, "kitchen.Served"),
		Bells:    world.NewInput[Bell](reg, "kitchen.Bell"),
	}
}

// Update posts the parcel of every bell the host rings.
func (g *Game) Update(ctx *world.Context) {
	for bell := range g.Bells.All(ctx) {
		addr, parcel := ParcelOf(bell.Body)
		// A kitchen's shard sets no outbox limits, so a post is never refused.
		_ = g.Parcels.PostDurable(ctx, addr, parcel)
	}
}

// ParcelOf returns the parcel the kitchen posts when the host rings bell, and the shard it posts it
// to. A bell with no rings is an empty parcel for the empty address.
func ParcelOf(bell Bell) (world.Address, Parcel) {
	if bell.Rings == 0 {
		return "", Parcel{}
	}

	parcel := Parcel{
		Dish:   "soup",
		Count:  uint16(bell.Rings),
		At:     bell.At,
		Weight: fixed.FromRatio(int64(bell.Rings), 2),
		For:    world.Entity(uint64(bell.Rings)<<32 | 1),
	}

	if bell.Rings%2 == 1 {
		parcel.Notes = []string{"fragile", ""}
	}

	return world.ShardAddress("kitchen", "table-"+strconv.Itoa(int(bell.Rings%3))), parcel
}
