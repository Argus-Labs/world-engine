// Package useshared calls two foreign constructors that both reach a shared internal helper.
package useshared

import (
	"github.com/argus-labs/world-engine/world"
	"github.com/argus-labs/world-engine/world/wiregen/testdata/foreign/lib"
)

// NewGame calls NewLeft (and references NewRight) which both reach sharedParts once.
func NewGame(reg *world.Registry) {
	lib.NewLeft(reg)
	lib.NewRight(reg)
}
