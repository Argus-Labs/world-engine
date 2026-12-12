// Package kitchen is the generator's fixture: a shard whose registered types take every shape the
// wire layer carries. Its generated files are checked in, and the tests of packages wire and
// wiregen hold the generated codecs to the reflection codec, value for value and byte for byte.
// Its components and singletons are public, so that the .proto file for clients has every shape
// too. Package pantry's are private; they stay in that file because the kitchen's types hold them.
//
// Regenerate with, from the repository root:
//
//	go run ./cli/cmd/world gen ./pkg/next/cardinal/wire/internal/kitchen ./pkg/next/cardinal/wire/internal/kitchen/pantry
//	go test ./pkg/next/cardinal/wire -run TestGoldenBytes -update
//
// The second command rewrites the golden bytes, which hold this shard's schema hash.
package kitchen

import (
	"strconv"

	"github.com/argus-labs/world-engine/pkg/next/cardinal"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/fixed"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/wire/internal/kitchen/pantry"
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
	Jar    pantry.Jar
	Shelf  pantry.Shelf
	Stock  pantry.Stock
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
	Wide    cardinal.List[uint64]
	Bools   cardinal.List[bool]
	Ratios  cardinal.List[Ratio]
	Doubles cardinal.List[float64]
	Strs    cardinal.List[string]
	VecList cardinal.List[Vec]
	Cells2  cardinal.List[Cell]
	Leaves  cardinal.List[Leaf]
	Jars    cardinal.List[pantry.Jar]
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
	ByKey   cardinal.Map[uint64, cardinal.List[int64]]
	ByLabel cardinal.Map[Label, [2]Vec]
	ByEnt   cardinal.Map[cardinal.Entity, bool]
	ByLevel cardinal.Map[Level, Cell]
	OfMaps  cardinal.Map[string, cardinal.Map[int32, bool]]
	OfBlobs cardinal.Map[string, cardinal.List[byte]]
	OfHash  cardinal.Map[int8, Hash]
}

// Empty is a component with no fields.
type Empty struct{}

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

// Ticket is an item of a queue.
type Ticket struct {
	Dish   Label
	Due    cardinal.TickNum
	Weight fixed.Fixed
	Extras cardinal.List[string]
}

// Parcel is a message to another shard: the message type of an outbox.
type Parcel struct {
	Dish   Label
	Count  uint16
	At     Vec
	Weight fixed.Fixed
	For    cardinal.Entity
	Notes  cardinal.List[string]
}

// Round is a singleton.
type Round struct {
	Number uint32
	Best   Vec
	Board  cardinal.Map[string, Score]
}

// Order is a command.
type Order struct {
	Dish  Label
	Count uint16
	Notes cardinal.List[string]
	For   cardinal.Entity
}

// Served is an event.
type Served struct {
	Dish Label
	To   cardinal.Entity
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
func Module() cardinal.ModuleDef {
	return cardinal.Module("kitchen", parts()...)
}

func parts() []cardinal.Part {
	return []cardinal.Part{
		cardinal.Component[Scalars](cardinal.Public),
		cardinal.Component[Shapes](cardinal.Public),
		cardinal.Component[Empty](cardinal.Public),
		cardinal.Component[Grid](cardinal.Public),
		cardinal.Component[Leaf](cardinal.Public),
		cardinal.Component[Measures](cardinal.Public),
		cardinal.Singleton[Round](cardinal.Public),
		cardinal.Singleton[Heat](cardinal.Public),
		cardinal.Queue[Ticket](),
		cardinal.Outbox[Parcel](),
		cardinal.Command[Order](),
		cardinal.Event[Served](),
		cardinal.Signal[Bell](cardinal.External),
		cardinal.Signal[Whisper](),
		cardinal.System[Cook](),
		cardinal.System[Waiter](),
	}
}

// Cook takes every input, so that a shard with this module starts.
type Cook struct {
	Orders   cardinal.Cmds[Order]
	Bells    cardinal.Recv[Bell]
	Whispers cardinal.Send[Whisper]
	Served   cardinal.Emit[Served]
	Tickets  cardinal.Push[Ticket]
	Parcels  cardinal.Post[Parcel]
}

// Run posts the parcel of every bell the host rings. Nothing but a system can post, so this is
// how a test puts messages in the outbox; the cook computes nothing else.
func (c Cook) Run(cardinal.Tick) {
	for bell := range c.Bells.All() {
		// A kitchen's shard sets no outbox limits, so a post is never refused.
		_ = c.Parcels.To(ParcelOf(bell))
	}
}

// ParcelOf returns the parcel the cook posts when the host rings bell, and the shard it posts it
// to. A bell with no rings is an empty parcel for the empty address.
func ParcelOf(bell Bell) (cardinal.Address, Parcel) {
	if bell.Rings == 0 {
		return "", Parcel{}
	}

	parcel := Parcel{
		Dish:   "soup",
		Count:  uint16(bell.Rings),
		At:     bell.At,
		Weight: fixed.FromRatio(int64(bell.Rings), 2),
		For:    cardinal.Entity(uint64(bell.Rings)<<32 | 1),
	}

	if bell.Rings%2 == 1 {
		parcel.Notes = cardinal.ListOf("fragile", "")
	}

	return cardinal.ShardAddress("kitchen", "table-"+strconv.Itoa(int(bell.Rings%3))), parcel
}

// Waiter hears what the cook whispers, and holds the tickets without taking any: what a test
// queues stays queued.
type Waiter struct {
	Heard   cardinal.Recv[Whisper]
	Tickets cardinal.Drain[Ticket]
}

// Run implements the system.
func (Waiter) Run(cardinal.Tick) {}
