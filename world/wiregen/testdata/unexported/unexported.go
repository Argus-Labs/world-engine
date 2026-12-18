// Package unexported registers a type the wire cannot carry.
package unexported

import "github.com/argus-labs/world-engine/world"

// A holds a field the wire would silently drop.
type A struct {
	X      int
	hidden int
}

// Hidden keeps the field in use.
func (a A) Hidden() int { return a.hidden }

// Register declares A.
func Register(reg *world.Registry) {
	world.NewTable[A](reg, "unexported.A")
}
