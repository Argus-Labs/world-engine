// Package chat is the chat shard: players say things, and the shard keeps the last lines. It
// hears from the game shard where each player is, and tells the game shard what each says.
//
// Everything the shard keeps and every message it takes or sends is declared in Module. The
// wire schema of those types is pinned in cardinal.lock, and wire.gen.go holds their codecs:
// run `world gen ./shards/chat/chat` after changing a type, and commit what it writes.
package chat

import (
	"github.com/argus-labs/world-engine/pkg/next/cardinal"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/isc"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/transport"
	"github.com/argus-labs/world-engine/pkg/template/multi-shard/pkg/bridge"
)

// ModuleName prefixes the wire name of every type the module declares: "chat.Line".
const ModuleName = "chat"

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

// game returns the address of the project's game shard.
func (c Config) game() cardinal.Address {
	return bridge.Game(c.Project)
}

// Module declares the chat: its tables, its messages, and its systems in the order they run.
func Module(cfg Config) cardinal.ModuleDef {
	return cardinal.Module(ModuleName,
		cardinal.Component[Member](cardinal.Public),
		cardinal.Component[Line](cardinal.Public),
		cardinal.Singleton[Log](),

		cardinal.Command[Say](),

		cardinal.Event[Spoke](),

		cardinal.System[HearGameSystem](),
		cardinal.System(SaySystem{Config: cfg}),
		cardinal.System[TrimLogSystem](),
	)
}

// Bridge declares the chat shard's side of the messages between the shards: it posts Said and
// takes Moved. The game shard declares the reverse.
func Bridge() cardinal.ModuleDef {
	return cardinal.Module(bridge.ModuleName,
		cardinal.Outbox[bridge.Said](),
		cardinal.Command[bridge.Moved](cardinal.From(cardinal.Shards)),
	)
}

// Modules is the shard's manifest: the chat's own module, and the modules it shares.
//
//   - transport.Module declares the signals with which the host tells the game about its sessions.
//   - isc.Module keeps the record of what the shard has taken from other shards, which is what
//     makes a message that is delivered twice apply once.
//   - Bridge declares the messages the shard exchanges with the game shard.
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
