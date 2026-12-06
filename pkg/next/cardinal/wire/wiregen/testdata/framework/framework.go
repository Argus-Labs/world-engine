// Package framework is a game whose manifest includes a module of the framework: the session
// signals of transport.Module. A test adds isc.Module to it and regenerates.
package framework

import (
	"github.com/argus-labs/world-engine/pkg/next/cardinal"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/transport"
)

// Score counts the sessions that were opened.
type Score struct {
	Opened uint32
}

// Count keeps Score from the session signals.
type Count struct {
	Connected cardinal.Recv[transport.Connected]
	Score     cardinal.WriteSingleton[Score]
}

// Run implements the system.
func (s Count) Run(cardinal.Tick) {
	for range s.Connected.All() {
		s.Score.Mut().Opened++
	}
}

// Module declares the game's own types.
func Module() cardinal.ModuleDef {
	return cardinal.Module("framework",
		cardinal.Singleton[Score](),
		cardinal.System[Count](),
	)
}

// Modules is the shard's manifest.
func Modules() []cardinal.ModuleDef {
	return []cardinal.ModuleDef{
		Module(),
		transport.Module(),
	}
}
