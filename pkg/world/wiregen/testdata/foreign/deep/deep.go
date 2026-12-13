// Package deep declares a module that package lib includes in turn.
package deep

import "github.com/argus-labs/world-engine/pkg/world"

// Ping is a signal the host injects.
type Ping struct {
	At uint64
}

// Quiet never leaves a tick, and so is not in a schema.
type Quiet struct {
	N int
}

// Module declares the deep module.
func Module() world.ModuleDef {
	return world.Module("deep",
		world.Signal[Ping](world.External),
		world.Signal[Quiet](),
	)
}
