// Package game is the shard's game. It starts empty: declare the game's state, its messages and
// its systems in Module.
//
// The wire schema of the declared types is pinned in cardinal.lock, and wire.gen.go holds their
// codecs: run `world gen ./shards/game/game` after changing a type, and commit what it writes.
package game

import (
	"github.com/argus-labs/world-engine/pkg/world"
	"github.com/argus-labs/world-engine/pkg/world/transport"
)

// ModuleName prefixes the wire name of every type the module declares: "game.Health".
const ModuleName = "game"

// Module declares the game: its tables, its messages, and its systems in the order they run.
//
//	world.Component[Health](world.Public),
//	world.Command[Heal](),
//	world.System[HealSystem](),
func Module() world.ModuleDef {
	return world.Module(ModuleName)
}

// Modules is the shard's manifest: the game's own module, and the framework modules it uses.
// transport.Module declares the signals with which the host tells the game about its sessions.
//
// `world gen` reads this function: a framework module named here gets its types into
// cardinal.lock, and `world gen --check` fails until it has.
func Modules() []world.ModuleDef {
	return []world.ModuleDef{
		transport.Module(),
		Module(),
	}
}
