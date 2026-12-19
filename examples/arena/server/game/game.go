// Package game is a two-seat race to the center of a track.
package game

import (
	"time"

	"github.com/argus-labs/world-engine/world"
	"github.com/argus-labs/world-engine/world/session"
)

type Racer struct{ Side, X int32 }
type Local struct{ Side int32 }
type Prize struct{ Winner int32 }
type Join struct{}
type Move struct{ Direction int32 }

type Game struct {
	Roster *session.Roster
	Racers world.Table[Racer]
	Local  world.Table[Local]
	Prize  world.Var[Prize]
	Joins  session.PlayerCommand[Join]
	Moves  session.PlayerCommand[Move]
}

//world:game
func New(reg *world.Registry) *Game {
	roster := session.NewRoster(reg, session.WithGrace(5*time.Second))

	return &Game{
		Roster: roster,
		Racers: world.NewTable[Racer](reg, "game.Racer", world.Public),
		Local:  world.NewTable[Local](reg, "game.Local", world.Owner),
		Prize:  world.NewVar[Prize](reg, "game.Prize", world.Public),
		Joins:  session.NewPlayerCommand[Join](reg, roster, "game.Join"),
		Moves:  session.NewPlayerCommand[Move](reg, roster, "game.Move"),
	}
}

func (g *Game) Update(ctx *world.Context) {
	g.Roster.Process(ctx)

	for e, cmd := range g.Joins.All(ctx) {
		g.join(e, cmd)
	}

	for e, cmd := range g.Moves.All(ctx) {
		g.move(e, cmd)
	}
}

func (g *Game) join(e world.Entity, cmd world.Cmd[Join]) {
	if g.Racers.Has(e) {
		return
	}

	if g.Racers.Len() >= 2 {
		cmd.Reject("both seats taken")

		return
	}

	side := int32(-1)

	if g.Racers.Len() == 0 {
		g.Prize.Set(Prize{})
	}

	for _, other := range g.Racers.All() {
		side = -other.Side
	}

	x := side * 3
	if g.occupied(x) {
		x = side * 4
	}

	g.Racers.Set(e, Racer{Side: side, X: x})
	g.Local.Set(e, Local{Side: side})
}

func (g *Game) move(e world.Entity, cmd world.Cmd[Move]) {
	racer, ok := g.Racers.Get(e)
	if !ok {
		cmd.Reject("join first")

		return
	}

	d := cmd.Body.Direction
	if d != 1 && d != -1 {
		cmd.Reject("move one step")

		return
	}

	racer.X += d
	if racer.X < -8 || racer.X > 8 || g.occupied(racer.X) {
		cmd.Reject("blocked")

		return
	}

	g.Racers.Set(e, racer)

	if racer.X == 0 && g.Prize.Get().Winner == 0 {
		g.Prize.Set(Prize{Winner: racer.Side})
	}
}

func (g *Game) occupied(x int32) bool {
	for _, racer := range g.Racers.All() {
		if racer.X == x {
			return true
		}
	}

	return false
}
