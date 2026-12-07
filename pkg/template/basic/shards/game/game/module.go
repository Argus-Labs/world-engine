// Package game is the example game: players with health who attack each other, and a graveyard
// for the ones who lose.
//
// Everything the shard keeps and every message it takes or sends is declared in Module. The
// wire schema of those types is pinned in cardinal.lock, and wire.gen.go holds their codecs:
// run `world gen` after changing a type, and commit what it writes.
package game

import (
	"github.com/argus-labs/world-engine/pkg/cardinal"
	"github.com/argus-labs/world-engine/pkg/cardinal/transport"
)

// ModuleName prefixes the wire name of every type the module declares: "game.Health".
const ModuleName = "game"

// Module declares the game: its tables, its messages, and its systems in the order they run.
func Module() cardinal.ModuleDef {
	return cardinal.Module(ModuleName,
		cardinal.Component[PlayerTag](cardinal.Public),
		cardinal.Component[Health](cardinal.Public),
		cardinal.Component[Gravestone](cardinal.Public),
		cardinal.Singleton[Presence](cardinal.Public),

		// Durable: the reply to CreatePlayer waits until its tick is in the journal, so a client
		// that is told its player exists never loses it to a crash. Other replies go out at once.
		cardinal.Command[CreatePlayer](cardinal.Durable()),
		cardinal.Command[AttackPlayer](),

		cardinal.Event[NewPlayer](),
		cardinal.Event[PlayerDeath](cardinal.To(func(e PlayerDeath) cardinal.Identity { return e.Killer })),

		cardinal.Signal[PlayerDied](),

		cardinal.Init[SpawnDefaultPlayers](),

		cardinal.System[TrackSessions](),
		cardinal.System[CreatePlayerSystem](),
		cardinal.System[RegenSystem](),
		cardinal.System[AttackPlayerSystem](),
		cardinal.System[GraveyardSystem](),
	)
}

// Modules is the shard's manifest: the game's own module, and the framework modules it uses.
// transport.Module declares the signals with which the host tells the game about its sessions.
//
// `world gen` reads this function: a framework module named here gets its types into
// cardinal.lock, and `world gen --check` fails until it has.
func Modules() []cardinal.ModuleDef {
	return []cardinal.ModuleDef{
		transport.Module(),
		Module(),
	}
}
