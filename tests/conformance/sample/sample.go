// Package sample defines the Slim v4 cross-runtime conformance game exercising every wire type,
// SyncMap, SyncVar, SyncPlayer, Command, Event ordering (Broadcast + To), host Input exclusion,
// and >4 KiB CompressedBaseline (raw DEFLATE).
package sample

import (
	"github.com/argus-labs/world-engine/world"
	"github.com/argus-labs/world-engine/world/session"
)

// Vec2 is a nested struct referenced by multiple wire types.
type Vec2 struct {
	X float32
	Y float32
}

// Row exercises every supported Slim v4 wire type.
type Row struct {
	Flag    bool
	I8      int8
	I16     int16
	I32     int32
	I64     int64
	U8      uint8
	U16     uint16
	U32     uint32
	U64     uint64
	Ref     world.ID
	F32     float32
	F64     float64
	Label   string
	Raw     []byte
	Fixed3  [3]int32
	Tags    []string
	Scores  map[string]int32
	Pos     Vec2
	History []Vec2
}

// Config is a replicated singleton.
type Config struct {
	Round uint32
	Title string
}

// Secret is per-player private state.
type Secret struct {
	OwnerID world.ID
	Tokens  uint64
}

// Action is a client command driving conformance scenarios.
type Action struct {
	Op    string // "seed", "bulk", "events", "reject", "secret"
	Count uint32
	Note  string
}

// Ping is a broadcast or addressed event carrying an explicit tag to verify orderIdx merge.
type Ping struct {
	Tag   string
	Value int64
}

// HostNote is a server-only host input; it must NEVER enter client schema.json or schemaHash.
type HostNote struct {
	Memo string
}

// Game holds all conformance stores, commands, events, and host inputs.
type Game struct {
	Sessions session.Signals
	Rows     world.SyncMap[world.ID, Row]
	Config   world.SyncVar[Config]
	Secret   world.SyncPlayer[Secret]
	Actions  world.Command[Action]
	Notice   world.Event[Ping]
	Direct   world.Event[Ping]
	HostNote world.Input[HostNote]
}

// New registers all conformance types on reg.
func New(reg *world.Registry) *Game {
	return &Game{
		Sessions: session.NewSignals(reg),
		Rows:     world.NewSyncMap[world.ID, Row](reg, "conf.Row"),
		Config:   world.NewSyncVar[Config](reg, "conf.Config"),
		Secret:   world.NewSyncPlayer[Secret](reg, "conf.Secret"),
		Actions:  world.NewCommand[Action](reg, "conf.Action"),
		Notice:   world.NewEvent[Ping](reg, "conf.Notice"),
		Direct:   world.NewEvent[Ping](reg, "conf.Direct"),
		HostNote: world.NewInput[HostNote](reg, "conf.HostNote"),
	}
}

// Init seeds initial singleton config.
func (g *Game) Init(*world.Context) {
	g.Config.Set(Config{Round: 1, Title: "v4-conformance"})
}

// Update handles conformance commands.
func (g *Game) Update(ctx *world.Context) {
	for range g.Sessions.Connected.All(ctx) {
		// Observed cleanly.
	}

	for range g.Sessions.Disconnected.All(ctx) {
		// Observed cleanly.
	}

	for range g.HostNote.All(ctx) {
		// Host-only input excluded from client schema.
	}

	for cmd := range g.Actions.All(ctx) {
		switch cmd.Body.Op {
		case "seed":
			id := ctx.NextID()
			g.Rows.Set(id, NewRow(id, cmd.Body.Note))
			g.Secret.Set(cmd.Sender, Secret{OwnerID: id, Tokens: 9007199254740993})
		case "bulk":
			n := cmd.Body.Count
			if n == 0 {
				n = 120
			}

			for range n {
				id := ctx.NextID()
				g.Rows.Set(id, NewRow(id, "bulk-payload-row-for-deflate-raw-baseline-compression"))
			}
		case "events":
			// Interleave Broadcast and To strictly: orderIdx 0, 1, 2, 3, 4.
			g.Notice.Broadcast(ctx, Ping{Tag: "b0", Value: 42})
			g.Direct.To(ctx, cmd.Sender, Ping{Tag: "t1", Value: 9007199254740993})
			g.Notice.Broadcast(ctx, Ping{Tag: "b2", Value: -9007199254740993})
			g.Direct.To(ctx, cmd.Sender, Ping{Tag: "t3", Value: 0})
			g.Notice.Broadcast(ctx, Ping{Tag: "b4", Value: 7})
		case "reject":
			cmd.Reject("denied: " + cmd.Body.Note)
		default:
			cmd.Reject("unknown op: " + cmd.Body.Op)
		}
	}
}

// NewRow constructs a canonical Row exercising boundary integers, floats, collections, and nested structs.
func NewRow(id world.ID, label string) Row {
	return Row{
		Flag:    true,
		I8:      -120,
		I16:     -32000,
		I32:     -1_000_000,
		I64:     -9007199254740993,
		U8:      250,
		U16:     65000,
		U32:     4_000_000_000,
		U64:     9007199254740993,
		Ref:     id,
		F32:     1.5,
		F64:     3.141592653589793,
		Label:   label,
		Raw:     []byte{0xde, 0xad, 0xbe, 0xef},
		Fixed3:  [3]int32{-1, 0, 1},
		Tags:    []string{"alpha", "beta"},
		Scores:  map[string]int32{"a": 1, "b": 2},
		Pos:     Vec2{X: 12.5, Y: -3.25},
		History: []Vec2{{X: 1, Y: 2}, {X: 3, Y: 4}},
	}
}
