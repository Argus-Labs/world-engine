// Package random is the review's second probe (F7): Draw hashes the same input with a new seed in
// every process, so two shards given the same inputs differ after the first tick.
package random

import (
	"hash/maphash"

	"github.com/argus-labs/world-engine/pkg/next/cardinal"
)

type Score struct{ Value uint64 }

type Draw struct {
	Score cardinal.WriteSingleton[Score]
}

func (s Draw) Run(cardinal.Tick) {
	s.Score.Set(Score{maphash.String(maphash.MakeSeed(), "same input")}) // want `maphash\.String hashes with a seed that is random in every process` `maphash\.MakeSeed makes a seed that is random in every process`
}
