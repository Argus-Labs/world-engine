// Package game is the game shard: players join, move around and leave. Every move is reported
// to the chat shard, and what a player says there is shown over its avatar here.
//
// Everything the shard keeps and every message it takes or sends is declared in Module. The
// wire schema of those types is pinned in cardinal.lock, and wire.gen.go holds their codecs:
// run `world gen ./shards/game/game` after changing a type, and commit what it writes.
package game

import (
	"github.com/argus-labs/world-engine/pkg/template/multi-shard/pkg/bridge"
	"github.com/argus-labs/world-engine/pkg/world"
	"github.com/argus-labs/world-engine/pkg/world/isc"
	"github.com/argus-labs/world-engine/pkg/world/transport"
)

// ModuleName prefixes the wire name of every type the module declares: "game.Position".
const ModuleName = "game"

// Config is what the shard is told when it starts. It decides what the systems compute, so a
// journal belongs to the configuration it was recorded under: the shard's main hands Encode's
// result to the host, which refuses to replay a journal under another.
type Config struct {
	// Project is the project the shard belongs to, which is the first half of every shard's
	// address.
	Project string
}

// Encode returns the configuration as the host records it with the journal.
func (c Config) Encode() []byte {
	return []byte("project=" + c.Project)
}

// chat returns the address of the project's chat shard.
func (c Config) chat() world.Address {
	return bridge.Chat(c.Project)
}

// Module declares the game: its tables, its messages, and its systems in the order they run.
func Module(cfg Config) world.ModuleDef {
	return world.Module(ModuleName,
		world.Component[Player](world.Public),
		world.Component[Position](world.Public),
		world.Component[Activity](world.Public),
		world.Component[Speech](world.Public),

		world.Command[Join](),
		world.Command[Move](),
		world.Command[Leave](),

		world.Event[PlayerJoined](),
		world.Event[PlayerMoved](),
		world.Event[PlayerLeft](),

		world.System(JoinSystem{Config: cfg}),
		world.System(MoveSystem{Config: cfg}),
		world.System[LeaveSystem](),
		world.System[IdleSystem](),
		world.System[HearChatSystem](),
		world.System[FadeSpeechSystem](),
	)
}

// Bridge declares the game shard's side of the messages between the shards: it posts Moved and
// takes Said. The chat shard declares the reverse.
func Bridge() world.ModuleDef {
	return world.Module(bridge.ModuleName,
		world.Outbox[bridge.Moved](),
		world.Command[bridge.Said](world.From(world.Shards)),
	)
}

// Modules is the shard's manifest: the game's own module, and the modules it shares.
//
//   - transport.Module declares the signals with which the host tells the game about its sessions.
//   - isc.Module keeps the record of what the shard has taken from other shards, which is what
//     makes a message that is delivered twice apply once.
//   - Bridge declares the messages the shard exchanges with the chat shard.
//
// `world gen` reads this function: a module named here gets its types into cardinal.lock, and
// `world gen --check` fails until it has.
func Modules(cfg Config) []world.ModuleDef {
	return []world.ModuleDef{
		transport.Module(),
		isc.Module(),
		Bridge(),
		Module(cfg),
	}
}
