// Package unexported registers a type the wire cannot carry.
package unexported

import "github.com/argus-labs/world-engine/pkg/next/cardinal"

// A holds a field the wire would silently drop.
type A struct {
	X      int
	hidden int
}

// Hidden keeps the field in use.
func (a A) Hidden() int { return a.hidden }

// Module declares A.
func Module() cardinal.ModuleDef {
	return cardinal.Module("unexported", cardinal.Component[A]())
}
