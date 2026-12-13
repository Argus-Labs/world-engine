// Package chat is the chat shard: players say things, and the shard keeps the last lines. It
// hears from the game shard where each player is, and tells the game shard what each says.
//
// Everything the shard keeps and every message it takes or sends is declared in Modules. The
// wire schema of those types is pinned in world.lock, and wire.gen.go holds their codecs:
// run `world gen ./shards/chat/chat` after changing a type, and commit what it writes.
package chat

import (
	"github.com/argus-labs/world-engine/pkg/template/multi-shard/pkg/bridge"
	"github.com/argus-labs/world-engine/pkg/world"
	"github.com/argus-labs/world-engine/pkg/world/isc"
	"github.com/argus-labs/world-engine/pkg/world/transport"
)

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
func (c Config) game() world.Address {
	return bridge.Game(c.Project)
}

// Modules lists the modules that make up the world, in execution order.
// The host, tests and `world gen` all use this list.
func Modules(cfg Config) []world.ModuleDef {
	return []world.ModuleDef{
		transport.Module(),
		isc.Module(),
		world.Module(bridge.ModuleName,
			world.Outbox[bridge.Said](),
			world.Command[bridge.Moved](world.From(world.Shards)),
		),
		world.Module("chat",
			world.Component[Member](world.Public),
			world.Component[Line](world.Public),
			world.Singleton[Log](),

			world.Command[Say](),

			world.Event[Spoke](),

			world.System[HearGameSystem](),
			world.System(SaySystem{Config: cfg}),
			world.System[TrimLogSystem](),
		),
	}
}
