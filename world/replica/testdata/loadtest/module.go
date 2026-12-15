// Package loadtest generates synthetic row updates for replica tests.
package loadtest

import "github.com/argus-labs/world-engine/world"

type Point struct{ X, Y float64 }
type Step struct{ Amount int }
type Moved struct{ Distance int }

type Stat struct{ N int }

// Advance moves the whole grid, bumps every Stat and emits one notification per input.
type Advance struct {
	Points world.Write[Point]
	Stats  world.Write[Stat]
	Steps  world.Cmds[Step]
	Moved  world.Emit[Moved]
}

func (s Advance) Run(t world.Tick) {
	for id, p := range s.Points.All() {
		p.X++
		p.Y = float64(t.Number % 17)
		s.Points.Set(id, p)
	}

	for id, st := range s.Stats.All() {
		st.N++
		s.Stats.Set(id, st)
	}

	s.Steps.Each(func(cmd world.Cmd[Step]) error {
		s.Moved.Send(Moved{Distance: cmd.Body.Amount})
		return nil
	})
}

func Module(every int) world.ModuleDef {
	return world.Module("loadtest",
		world.Component[Point](world.Public, world.SyncEvery(every)),
		world.Component[Stat](world.Owner),
		world.Command[Step](),
		world.Event[Moved](),
		world.System(Advance{}),
	)
}
