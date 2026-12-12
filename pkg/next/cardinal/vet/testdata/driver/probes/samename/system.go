// Package cardinal is the review's first probe (F7), in a game package named like the framework:
// Regen changes a slice in its tuning, and the manifest's template shares that slice with every
// shard built from it, so two shards built from one manifest give different first ticks.
package cardinal

import engine "github.com/argus-labs/world-engine/pkg/next/cardinal"

type Tuning struct{ Weights []int }

type Score struct{ Total int }

type Regen struct {
	Tuning Tuning
	Score  engine.WriteSingleton[Score]
}

func (s Regen) Run(engine.Tick) {
	s.Tuning.Weights[0]++
	s.Score.Set(Score{s.Tuning.Weights[0]})
}

// Module is the probe's manifest.
func Module() engine.ModuleDef {
	return engine.Module("sport", engine.Singleton[Score](), engine.System(Regen{Tuning: Tuning{Weights: []int{0}}}))
}
