// Package loadtest generates synthetic row updates for state sync tests.
package loadtest

import "github.com/argus-labs/world-engine/world"

type Point struct{ X, Y float64 }
type Step struct{ Amount int }
type Moved struct{ Distance int }

// Game moves every Point each tick and emits one Moved event per Step command.
type Game struct {
	Points world.Table[Point]
	Steps  world.Command[Step]
	Moved  world.Event[Moved]
}

// New constructs a loadtest game against reg.
func New(reg *world.Registry) world.Game {
	return &Game{
		Points: world.NewTable[Point](reg, "loadtest.Point", world.Public),
		Steps:  world.NewCommand[Step](reg, "loadtest.Step"),
		Moved:  world.NewEvent[Moved](reg, "loadtest.Moved"),
	}
}

// Update advances every point and broadcasts one Moved event per Step command.
func (g *Game) Update(ctx *world.Context) {
	for id, p := range g.Points.All() {
		p.X++
		p.Y = float64(ctx.Tick % 17)
		g.Points.Set(id, p)
	}

	for cmd := range g.Steps.All(ctx) {
		g.Moved.Broadcast(ctx, Moved{Distance: cmd.Body.Amount})
	}
}
