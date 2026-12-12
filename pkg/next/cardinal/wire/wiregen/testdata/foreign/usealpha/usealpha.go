// Package usealpha is a game that includes one of lib's modules beside its own.
package usealpha

import (
	"github.com/argus-labs/world-engine/pkg/next/cardinal"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/wire/wiregen/testdata/foreign/lib"
)

// Own is the game's own component.
type Own struct {
	N int32
}

// Module declares the game's own module.
func Module() cardinal.ModuleDef {
	return cardinal.Module("usealpha", cardinal.Component[Own]())
}

// Modules is the shard's manifest.
func Modules() []cardinal.ModuleDef {
	return []cardinal.ModuleDef{Module(), lib.Alpha()}
}
