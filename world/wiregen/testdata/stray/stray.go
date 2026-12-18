// Package stray passes a world registration constructor as a function value instead of calling it
// directly, which the generator refuses.
package stray

import "github.com/argus-labs/world-engine/world"

// A is a table row.
type A struct {
	X int
}

// Register tries to register A indirectly through a function value.
func Register(reg *world.Registry) {
	fn := world.NewTable[A]
	fn(reg, "stray.A")
}
