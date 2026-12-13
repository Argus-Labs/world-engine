// Package game defines the world. Declare state, messages and systems in Modules.
//
// The wire schema of the declared types is pinned in world.lock, and wire.gen.go holds their
// codecs: run `world gen ./shards/game/game` after changing a type, and commit what it writes.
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
		// Add declarations after the name, e.g. world.Module("game", world.Component[Health]()).
		world.Module("game"),
	)
}
