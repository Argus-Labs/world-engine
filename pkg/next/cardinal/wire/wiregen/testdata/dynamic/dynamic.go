// Package dynamic names its module at run time, which the generator cannot read.
package dynamic

import "github.com/argus-labs/world-engine/pkg/next/cardinal"

// A is a component.
type A struct {
	X int
}

// Module declares A under a name only the caller knows.
func Module(name string) cardinal.ModuleDef {
	return cardinal.Module(name, cardinal.Component[A]())
}
