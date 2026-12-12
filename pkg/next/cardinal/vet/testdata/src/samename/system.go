// Package cardinal is a game package with the framework's name, the review's probe (F7): Regen
// changes a slice in its tuning, so two shards built from the same manifest give different first
// ticks. The analyzers must tell the game from the framework by import path, not by name.
package cardinal

import engine "github.com/argus-labs/world-engine/pkg/next/cardinal"

type Tuning struct{ Weights []int }

type Score struct{ Total int }

type Regen struct {
	Tuning Tuning
	Score  engine.WriteSingleton[Score]
}

func (s Regen) Run(engine.Tick) {
	s.Tuning.Weights[0]++ // want `system field Tuning is written by a method of the system`
	s.Score.Set(Score{s.Tuning.Weights[0]})
}

// Steady is the control: it reads the same tuning and writes only through its handle.
type Steady struct {
	Tuning Tuning
	Score  engine.WriteSingleton[Score]
}

func (s Steady) Run(engine.Tick) {
	weights := s.Tuning.Weights
	s.Score.Set(Score{weights[0] + 1})
}

// Tick is a type of this package that shares the framework's name: Run(Tick) does not make a
// system, so Counter may keep state in its fields.
type Tick struct{}

type Counter struct{ counts []int }

func (c Counter) Run(Tick) { c.counts[0]++ }
