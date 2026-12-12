// Package control is the two probes written within the rules: Regen reads its tuning and never
// writes it, and Draw hashes with a fixed function. No analyzer reports anything here.
package control

import (
	"hash/fnv"

	"github.com/argus-labs/world-engine/pkg/next/cardinal"
)

type Tuning struct{ Weights []int }

type Score struct{ Total uint64 }

type Regen struct {
	Tuning Tuning
	Score  cardinal.WriteSingleton[Score]
}

func (s Regen) Run(cardinal.Tick) {
	s.Score.Set(Score{uint64(s.Tuning.Weights[0]) + 1})
}

type Draw struct {
	Score cardinal.WriteSingleton[Score]
}

func (s Draw) Run(cardinal.Tick) {
	h := fnv.New64a()
	_, _ = h.Write([]byte("same input"))

	s.Score.Set(Score{h.Sum64()})
}
