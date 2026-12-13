// Package game is the game shard: players join, move around and leave. Every move is reported
// to the chat shard, and what a player says there is shown over its avatar here.
//
// Everything the shard keeps and every message it takes or sends is declared in Modules. The
// wire schema of those types is pinned in world.lock, and wire.gen.go holds their codecs:
// run `world gen ./shards/game/game` after changing a type, and commit what it writes.
package game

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

// chat returns the address of the project's chat shard.
func (c Config) chat() world.Address {
	return bridge.Chat(c.Project)
}

// Modules lists the modules that make up the world, in execution order.
// The host, tests and `world gen` all use this list.
func Modules(cfg Config) []world.ModuleDef {
	return []world.ModuleDef{
		transport.Module(),
		isc.Module(),
		world.Module(bridge.ModuleName,
			world.Outbox[bridge.Moved](),
			world.Command[bridge.Said](world.From(world.Shards)),
		),
		world.Module("game",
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
		),
	}
}
