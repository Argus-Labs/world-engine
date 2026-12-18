// Package dynamic names its table at run time, which the generator cannot read.
package dynamic

import "github.com/argus-labs/world-engine/world"

// A is a table row.
type A struct {
	X int
}

// Register declares A under a name only the caller knows.
func Register(reg *world.Registry, name string) {
	world.NewTable[A](reg, name)
}
