// Package control is the two probes written within the rules: Regen reads its tuning and never
// writes it, and Draw hashes with a fixed function. Every check passes it, and it replays.
package control

import (
	"hash/fnv"

	"github.com/argus-labs/world-engine/pkg/world"
)

type Tuning struct{ Weights []int }

type Score struct{ Total uint64 }

type Hash struct{ Value uint64 }

type Regen struct {
	Tuning Tuning
	Score  world.WriteSingleton[Score]
}

func (s Regen) Run(world.Tick) {
	s.Score.Set(Score{uint64(s.Tuning.Weights[0]) + 1})
}

type Draw struct {
	Hash world.WriteSingleton[Hash]
}

func (s Draw) Run(world.Tick) {
	h := fnv.New64a()
	_, _ = h.Write([]byte("same input"))

	s.Hash.Set(Hash{h.Sum64()})
}

// Module is the control's manifest.
func Module() world.ModuleDef {
	return world.Module("control",
		world.Singleton[Score](),
		world.Singleton[Hash](),
		world.System(Regen{Tuning: Tuning{Weights: []int{0}}}),
		world.System[Draw](),
	)
}
