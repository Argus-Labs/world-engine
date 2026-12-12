// Package useshared includes a module whose types the generator cannot attribute: lib.Left
// registers through a function that lib.Right reaches too.
package useshared

import (
	"github.com/argus-labs/world-engine/pkg/world"
	"github.com/argus-labs/world-engine/pkg/world/wire/wiregen/testdata/foreign/lib"
)

// Modules is the shard's manifest.
func Modules() []world.ModuleDef {
	return []world.ModuleDef{lib.Left()}
}
