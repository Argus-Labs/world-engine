// Package loadtest generates synthetic row updates for replica tests.
package loadtest

import "github.com/argus-labs/world-engine/pkg/next/cardinal"

type Point struct{ X, Y float64 }
type Step struct{ Amount int }
type Moved struct{ Distance int }

// Advance moves the whole grid and emits one notification per input.
type Advance struct {
	Points cardinal.Write[Point]
	Steps  cardinal.Cmds[Step]
	Moved  cardinal.Emit[Moved]
}

func (s Advance) Run(t cardinal.Tick) {
	for id, p := range s.Points.All() {
		p.X++
		p.Y = float64(t.Number % 17)
		s.Points.Set(id, p)
	}

	s.Steps.Each(func(cmd cardinal.Cmd[Step]) error {
		s.Moved.Send(Moved{Distance: cmd.Body.Amount})
		return nil
	})
}

func Module(every int) cardinal.ModuleDef {
	return cardinal.Module("loadtest",
		cardinal.Component[Point](cardinal.Public, cardinal.SyncEvery(every)),
		cardinal.Command[Step](),
		cardinal.Event[Moved](),
		cardinal.System[Advance](),
	)
}
