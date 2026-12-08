// Package stale has generated code from before its types changed, which no longer compiles, and
// no lock.
package stale

import "github.com/argus-labs/world-engine/pkg/next/cardinal"

// Health is a component.
type Health struct {
	HP  int
	Max int
}

// Module declares Health.
func Module() cardinal.ModuleDef {
	return cardinal.Module("stale", cardinal.Component[Health]())
}
