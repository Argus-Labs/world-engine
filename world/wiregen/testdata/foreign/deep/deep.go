// Package deep declares a helper constructor that package lib calls in turn.
package deep

import "github.com/argus-labs/world-engine/world"

// Ping is an input the host injects.
type Ping struct {
	At uint64
}

// NewDeep registers deep's input.
func NewDeep(reg *world.Registry) world.Input[Ping] {
	return world.NewInput[Ping](reg, "deep.Ping")
}
