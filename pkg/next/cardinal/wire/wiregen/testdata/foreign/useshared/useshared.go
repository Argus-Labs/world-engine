// Package useshared includes a module whose types the generator cannot attribute: lib.Left
// registers through a function that lib.Right reaches too.
package useshared

import (
	"github.com/argus-labs/world-engine/pkg/next/cardinal"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/wire/wiregen/testdata/foreign/lib"
)

// Modules is the shard's manifest.
func Modules() []cardinal.ModuleDef {
	return []cardinal.ModuleDef{lib.Left()}
}
