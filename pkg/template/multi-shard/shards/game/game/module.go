// Package game is the game shard: players join, move around and leave. Every move is reported
// to the chat shard, and what a player says there is shown over its avatar here.
//
// Everything the shard keeps and every message it takes or sends is declared in Module. The
// wire schema of those types is pinned in cardinal.lock, and wire.gen.go holds their codecs:
// run `world gen ./shards/game/game` after changing a type, and commit what it writes.
package game

import (
	"github.com/argus-labs/world-engine/pkg/next/cardinal"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/isc"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/transport"
	"github.com/argus-labs/world-engine/pkg/template/multi-shard/pkg/bridge"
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
func (c Config) chat() cardinal.Address {
	return bridge.Chat(c.Project)
}

// Module declares the game: its tables, its messages, and its systems in the order they run.
func Module(cfg Config) cardinal.ModuleDef {
	return cardinal.Module(ModuleName,
		cardinal.Component[Player](cardinal.Public),
		cardinal.Component[Position](cardinal.Public),
		cardinal.Component[Activity](cardinal.Public),
		cardinal.Component[Speech](cardinal.Public),

		cardinal.Command[Join](),
		cardinal.Command[Move](),
		cardinal.Command[Leave](),

		cardinal.Event[PlayerJoined](),
		cardinal.Event[PlayerMoved](),
		cardinal.Event[PlayerLeft](),

		cardinal.System(JoinSystem{Config: cfg}),
		cardinal.System(MoveSystem{Config: cfg}),
		cardinal.System[LeaveSystem](),
		cardinal.System[IdleSystem](),
		cardinal.System[HearChatSystem](),
		cardinal.System[FadeSpeechSystem](),
	)
}

// Bridge declares the game shard's side of the messages between the shards: it posts Moved and
// takes Said. The chat shard declares the reverse.
func Bridge() cardinal.ModuleDef {
	return cardinal.Module(bridge.ModuleName,
		cardinal.Outbox[bridge.Moved](),
		cardinal.Command[bridge.Said](cardinal.From(cardinal.Shards)),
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
func Modules(cfg Config) []cardinal.ModuleDef {
	return []cardinal.ModuleDef{
		transport.Module(),
		isc.Module(),
		Bridge(),
		Module(cfg),
	}
}
