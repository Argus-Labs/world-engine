// Package stale has generated code from before its types changed, which no longer compiles, and
// no lock.
package stale

import "github.com/argus-labs/world-engine/world"

// Health is a table row.
type Health struct {
	HP  int
	Max int
}

// Register declares Health.
func Register(reg *world.Registry) {
	world.NewTable[Health](reg, "stale.Health")
}
