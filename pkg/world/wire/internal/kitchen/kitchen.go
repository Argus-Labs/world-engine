// Package kitchen is the generator's fixture: a shard whose registered types take every shape the
// wire layer carries. Its generated files are checked in, and the tests of packages wire and
// wiregen hold the generated codecs to the reflection codec, value for value and byte for byte.
// Its components and singletons are public, so that the .proto file for clients has every shape
// too. Package pantry's are private; they stay in that file because the kitchen's types hold them.
//
// Regenerate with, from the repository root:
//
//	go run ./cli/cmd/world gen ./pkg/world/wire/internal/kitchen ./pkg/world/wire/internal/kitchen/pantry
//	go test ./pkg/world/wire -run TestGoldenBytes -update
//
// The second command rewrites the golden bytes, which hold this shard's schema hash.
package kitchen

import (
	"strconv"

	"github.com/argus-labs/world-engine/pkg/world"
	"github.com/argus-labs/world-engine/pkg/world/fixed"
	"github.com/argus-labs/world-engine/pkg/world/wire/internal/kitchen/pantry"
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
	Jar    pantry.Jar
	Shelf  pantry.Shelf
	Stock  pantry.Stock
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
	Wide    world.List[uint64]
	Bools   world.List[bool]
	Ratios  world.List[Ratio]
	Doubles world.List[float64]
	Strs    world.List[string]
	VecList world.List[Vec]
	Cells2  world.List[Cell]
	Leaves  world.List[Leaf]
	Jars    world.List[pantry.Jar]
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
	ByKey   world.Map[uint64, world.List[int64]]
	ByLabel world.Map[Label, [2]Vec]
	ByEnt   world.Map[world.Entity, bool]
	ByLevel world.Map[Level, Cell]
	OfMaps  world.Map[string, world.Map[int32, bool]]
	OfBlobs world.Map[string, world.List[byte]]
	OfHash  world.Map[int8, Hash]
}

// Empty is a component with no fields.
type Empty struct{}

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

// Ticket is an item of a queue.
type Ticket struct {
	Dish   Label
	Due    world.TickNum
	Weight fixed.Fixed
	Extras world.List[string]
}

// Parcel is a message to another shard: the message type of an outbox.
type Parcel struct {
	Dish   Label
	Count  uint16
	At     Vec
	Weight fixed.Fixed
	For    world.Entity
	Notes  world.List[string]
}

// Round is a singleton.
type Round struct {
	Number uint32
	Best   Vec
	Board  world.Map[string, Score]
}

// Order is a command.
type Order struct {
	Dish  Label
	Count uint16
	Notes world.List[string]
	For   world.Entity
}

// Served is an event.
type Served struct {
	Dish Label
	To   world.Entity
	Heat Heat
	Jar  pantry.Jar
}

// Bell is a signal the host injects.
type Bell struct {
	Rings uint8
	At    Vec
}

// Whisper is a signal that never leaves a tick, so the wire does not know it.
type Whisper struct {
	Text string
}

// Module declares the kitchen's types.
func Module() world.ModuleDef {
	return world.Module("kitchen", parts()...)
}

func parts() []world.Part {
	return []world.Part{
		world.Component[Scalars](world.Public),
		world.Component[Shapes](world.Public),
		world.Component[Empty](world.Public),
		world.Component[Grid](world.Public),
		world.Component[Leaf](world.Public),
		world.Component[Measures](world.Public),
		world.Singleton[Round](world.Public),
		world.Singleton[Heat](world.Public),
		world.Queue[Ticket](),
		world.Outbox[Parcel](),
		world.Command[Order](),
		world.Event[Served](),
		world.Signal[Bell](world.External),
		world.Signal[Whisper](),
		world.System(Cook{}),
		world.System(Waiter{}),
	}
}

// Cook takes every input, so that a shard with this module starts.
type Cook struct {
	Orders   world.Cmds[Order]
	Bells    world.Recv[Bell]
	Whispers world.Send[Whisper]
	Served   world.Emit[Served]
	Tickets  world.Push[Ticket]
	Parcels  world.Post[Parcel]
}

// Run posts the parcel of every bell the host rings. Nothing but a system can post, so this is
// how a test puts messages in the outbox; the cook computes nothing else.
func (c Cook) Run(world.Tick) {
	for bell := range c.Bells.All() {
		// A kitchen's shard sets no outbox limits, so a post is never refused.
		_ = c.Parcels.To(ParcelOf(bell))
	}
}

// ParcelOf returns the parcel the cook posts when the host rings bell, and the shard it posts it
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
		parcel.Notes = world.ListOf("fragile", "")
	}

	return world.ShardAddress("kitchen", "table-"+strconv.Itoa(int(bell.Rings%3))), parcel
}

// Waiter hears what the cook whispers, and holds the tickets without taking any: what a test
// queues stays queued.
type Waiter struct {
	Heard   world.Recv[Whisper]
	Tickets world.Drain[Ticket]
}

// Run implements the system.
func (Waiter) Run(world.Tick) {}
