// Package control is the two probes written within the rules: Regen reads its tuning and never
// writes it, and Draw hashes with a fixed function. Every check passes it, and it replays.
package control

import (
	"hash/fnv"

	"github.com/argus-labs/world-engine/pkg/next/cardinal"
)

type Tuning struct{ Weights []int }

type Score struct{ Total uint64 }

type Hash struct{ Value uint64 }

type Regen struct {
	Tuning Tuning
	Score  cardinal.WriteSingleton[Score]
}

func (s Regen) Run(cardinal.Tick) {
	s.Score.Set(Score{uint64(s.Tuning.Weights[0]) + 1})
}

type Draw struct {
	Hash cardinal.WriteSingleton[Hash]
}

func (s Draw) Run(cardinal.Tick) {
	h := fnv.New64a()
	_, _ = h.Write([]byte("same input"))

	s.Hash.Set(Hash{h.Sum64()})
}

// Module is the control's manifest.
func Module() cardinal.ModuleDef {
	return cardinal.Module("control",
		cardinal.Singleton[Score](),
		cardinal.Singleton[Hash](),
		cardinal.System(Regen{Tuning: Tuning{Weights: []int{0}}}),
		cardinal.System[Draw](),
	)
}
