// Package deep declares a module that package lib includes in turn.
package deep

import "github.com/argus-labs/world-engine/pkg/next/cardinal"

// Ping is a signal the host injects.
type Ping struct {
	At uint64
}

// Quiet never leaves a tick, and so is not in a schema.
type Quiet struct {
	N int
}

// Module declares the deep module.
func Module() cardinal.ModuleDef {
	return cardinal.Module("deep",
		cardinal.Signal[Ping](cardinal.External),
		cardinal.Signal[Quiet](),
	)
}
