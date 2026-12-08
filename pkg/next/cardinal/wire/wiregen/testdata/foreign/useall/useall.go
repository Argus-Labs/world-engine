// Package useall is a game with no type of its own: every module of its manifest is another
// package's, named in the ways a manifest can name one.
package useall

import (
	"github.com/argus-labs/world-engine/pkg/next/cardinal"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/wire/wiregen/testdata/foreign/lib"
)

// Modules is the shard's manifest: a module held in a variable, one a function returns, and a
// list that holds a module of a third package.
func Modules() []cardinal.ModuleDef {
	mods := []cardinal.ModuleDef{lib.Gamma, lib.Delta()}

	return append(mods, lib.Both()...)
}
