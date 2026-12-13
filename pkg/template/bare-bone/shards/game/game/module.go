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
// The host, tests and `world gen` all use this list.
func Modules() []world.ModuleDef {
	return []world.ModuleDef{
		transport.Module(),
		// Add declarations after the name, e.g. world.Module("game", world.Component[Health]()).
		world.Module("game"),
	}
}
