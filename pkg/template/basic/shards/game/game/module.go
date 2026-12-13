// Package game is the example game: players with health who attack each other, and a graveyard
// for the ones who lose.
//
// Everything the world keeps and every message it takes or sends is declared in Modules. The
// wire schema of those types is pinned in world.lock, and wire.gen.go holds their codecs:
// run `world gen` after changing a type, and commit what it writes.
package game

import (
	"github.com/argus-labs/world-engine/pkg/world"
	"github.com/argus-labs/world-engine/pkg/world/transport"
)

// Modules lists the modules that make up the world, in execution order.
// Run and Tick use the same modules. `world gen` supplies WireModules.
func Modules() []world.ModuleDef {
	return WireModules(
		transport.Module(),
		world.Module("game",
			world.Component[PlayerTag](world.Public),
			world.Component[Health](world.Public),
			world.Component[Gravestone](world.Public),
			world.Singleton[Presence](world.Public),

			world.Command[CreatePlayer](),
			world.Command[AttackPlayer](),

			world.Event[NewPlayer](),
			world.Event[PlayerDeath](world.To(func(e PlayerDeath) world.Identity { return e.Killer })),

			world.Signal[PlayerDied](),

			world.Init[SpawnDefaultPlayers](),

			world.System[TrackSessions](),
			world.System[CreatePlayerSystem](),
			world.System[RegenSystem](),
			world.System[AttackPlayerSystem](),
			world.System[GraveyardSystem](),
		),
	)
}
