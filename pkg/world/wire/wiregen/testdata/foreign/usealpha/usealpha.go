// Package usealpha is a game that includes one of lib's modules beside its own.
package usealpha

import (
	"github.com/argus-labs/world-engine/pkg/world"
	"github.com/argus-labs/world-engine/pkg/world/wire/wiregen/testdata/foreign/lib"
)

// Own is the game's own component.
type Own struct {
	N int32
}

// Module declares the game's own module.
func Module() world.ModuleDef {
	return world.Module("usealpha", world.Component[Own]())
}

// Modules is the shard's manifest.
func Modules() []world.ModuleDef {
	return []world.ModuleDef{Module(), lib.Alpha()}
}
