// Package stray registers a type where the generator cannot tell which module declares it.
package stray

import "github.com/argus-labs/world-engine/pkg/next/cardinal"

// A is registered inside the Module call.
type A struct {
	X int
}

// B is registered in a function no Module call reaches.
type B struct {
	Y int
}

// Module declares A.
func Module() cardinal.ModuleDef {
	return cardinal.Module("stray", cardinal.Component[A]())
}

// Extra returns a part for a caller in another package to add.
func Extra() cardinal.Part {
	return cardinal.Component[B]()
}
