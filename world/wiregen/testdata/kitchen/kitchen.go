// Package kitchen is a multi-package shard fixture that exercises every wire kind, visibility,
// scalar type, collection shape, structural nested struct naming, recursive struct, non-struct
// registered type, unexported sub-package type, and snapshotter.
package kitchen

import (
	"github.com/argus-labs/world-engine/world"
	"github.com/argus-labs/world-engine/world/fixed"
	"github.com/argus-labs/world-engine/world/wiregen/testdata/kitchen/pantry"
)

// Level is a named uint8, which travels as uint32<8> rather than bytes.
type Level uint8

// Hash is a named fixed-length byte array, which travels as bytes<8>.
type Hash [8]byte

// Blob is a named byte slice, which travels as bytes.
type Blob []byte

// Ranks is a named slice type.
type Ranks []int32

// Bag is a named map type, registered directly as a non-struct var and also held in structs.
type Bag map[string]int32

// Score is a named scalar registered directly as a non-struct var.
type Score int64

// Vec is a Go struct held in multiple fields so it gets independent structural wire names.
type Vec struct {
	X float64
	Y float64
}

// Cell holds a map inside a nested struct, to exercise non-nil map decoding everywhere.
type Cell struct {
	Name  string
	Props map[string]int32
}

// Scalars exercises every wire scalar kind and zero-length array skipping.
type Scalars struct {
	Flag   bool
	I8     int8
	I16    int16
	I32    int32
	I64    int64
	Int    int
	U8     uint8
	U16    uint16
	U32    uint32
	U64    uint64
	Uint   uint
	F32    float32
	F64    float64
	Text   string
	Who    world.Entity
	Amount fixed.Fixed
	Lvl    Level
	Pad    [0]int
}

// Shapes exercises every collection and nesting shape the wire layer carries.
type Shapes struct {
	Blob     Blob
	Raw      [5]byte
	Hash     Hash
	Levels   [3]Level
	Blobs    [][]byte
	OfHash   map[int8]Hash
	Nums     Ranks
	Words    []string
	Pos      Vec
	Aim      Vec
	Corners  [2]Vec
	Matrix   [][]int32
	MapOfMap map[string]map[int32]Vec
	ByEntity map[world.Entity]fixed.Fixed
	Bags     []Bag
	TwoBags  [2]Bag
	Cell     Cell
	Cells    [2]Cell
	CellMap  map[string]Cell
}

// Tree is a recursive struct through both a slice and a map.
type Tree struct {
	Label    string
	Children []Tree
	Named    map[string]Tree
}

// Ticket is an owner-visible table that holds a private table from another package.
type Ticket struct {
	Jar  pantry.Jar
	Note string
}

// Alarm is a timer payload.
type Alarm struct {
	Dish string
}

// Parcel is an outbox payload.
type Parcel struct {
	OrderID uint64
	Items   []string
}

// Order is a player command.
type Order struct {
	Dish  string
	Pos   Vec
	Extra map[string]int32
}

// PingDetail is a struct held only by an input (never sent to clients).
type PingDetail struct {
	Origin string
}

// Ping is a host input.
type Ping struct {
	At     uint64
	Detail PingDetail
}

// Served is an event emitted to clients.
type Served struct {
	Dish string
	Cost fixed.Fixed
}

type notesSnap struct {
	data []byte
}

func (n *notesSnap) SaveSnapshot() (uint32, []byte, error) {
	return 1, append([]byte(nil), n.data...), nil
}

func (n *notesSnap) LoadSnapshot(_ uint32, data []byte) error {
	n.data = append([]byte(nil), data...)
	return nil
}

// Game holds every registered store and message of the kitchen shard.
type Game struct {
	Pantry  *pantry.Pantry
	Scalars world.Table[Scalars]
	Shapes  world.Table[Shapes]
	Trees   world.Table[Tree]
	Tickets world.Table[Ticket]
	Score   world.Var[Score]
	Bag     world.Var[Bag]
	Alarms  world.Timers[Alarm]
	Parcels world.Outbox[Parcel]
	Orders  world.Command[Order]
	Pings   world.Input[Ping]
	Served  world.Event[Served]
	Notes   *notesSnap
}

// Update implements world.Game.
func (*Game) Update(*world.Context) {}

// NewGame builds the kitchen shard.
func NewGame(reg *world.Registry) *Game {
	notes := &notesSnap{}
	world.RegisterSnapshotter(reg, "kitchen.Notes", notes, world.PerWorld)

	return &Game{
		Pantry:  pantry.NewPantry(reg),
		Scalars: world.NewTable[Scalars](reg, "kitchen.Scalars", world.Public),
		Shapes:  world.NewTable[Shapes](reg, "kitchen.Shapes", world.Public),
		Trees:   world.NewTable[Tree](reg, "kitchen.Tree", world.Public),
		Tickets: world.NewTable[Ticket](reg, "kitchen.Ticket", world.Owner),
		Score:   world.NewVar[Score](reg, "kitchen.Score", world.Public, world.PerWorld),
		Bag:     world.NewVar[Bag](reg, "kitchen.Bag"),
		Alarms:  world.NewTimers[Alarm](reg, "kitchen.Alarm", world.PerWorld),
		Parcels: world.NewOutbox[Parcel](reg, "kitchen.Parcel"),
		Orders:  world.NewCommand[Order](reg, "kitchen.Order", world.From(world.Players)),
		Pings:   world.NewInput[Ping](reg, "kitchen.Ping", world.From(world.Host)),
		Served:  world.NewEvent[Served](reg, "kitchen.Served"),
		Notes:   notes,
	}
}
