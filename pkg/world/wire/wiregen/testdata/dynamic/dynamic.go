// Package dynamic names its module at run time, which the generator cannot read.
package dynamic

import "github.com/argus-labs/world-engine/pkg/world"

// A is a component.
type A struct {
	X int
}

// Module declares A under a name only the caller knows.
func Module(name string) world.ModuleDef {
	return world.Module(name, world.Component[A]())
}
