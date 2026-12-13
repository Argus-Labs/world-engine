// Package random is the review's second probe (F7): Draw hashes the same input with a new seed
// each time, so two shards given the same inputs give different first ticks.
package random

import (
	"hash/maphash"

	"github.com/argus-labs/world-engine/pkg/world"
)

type Score struct{ Value uint64 }

type Draw struct {
	Score world.WriteSingleton[Score]
}

func (s Draw) Run(world.Tick) {
	s.Score.Set(Score{maphash.String(maphash.MakeSeed(), "same input")})
}

// Module is the probe's manifest.
func Module() world.ModuleDef {
	return world.Module("random", world.Singleton[Score](), world.System(Draw{}))
}
