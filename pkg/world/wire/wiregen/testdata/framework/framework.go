// Package framework is a game whose manifest includes a module of the framework: the session
// signals of transport.Module. A test adds isc.Module to it and regenerates.
package framework

import (
	"github.com/argus-labs/world-engine/pkg/world"
	"github.com/argus-labs/world-engine/pkg/world/transport"
)

// Score counts the sessions that were opened.
type Score struct {
	Opened uint32
}

// Count keeps Score from the session signals.
type Count struct {
	Connected world.Recv[transport.Connected]
	Score     world.WriteSingleton[Score]
}

// Run implements the system.
func (s Count) Run(world.Tick) {
	for range s.Connected.All() {
		s.Score.Mut().Opened++
	}
}

// Module declares the game's own types.
func Module() world.ModuleDef {
	return world.Module("framework",
		world.Singleton[Score](),
		world.System[Count](),
	)
}

// Modules is the shard's manifest.
func Modules() []world.ModuleDef {
	return []world.ModuleDef{
		Module(),
		transport.Module(),
	}
}
