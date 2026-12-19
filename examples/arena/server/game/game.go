// Package game is a two-seat race to the center of a track.
package game

import (
	"time"

	"github.com/argus-labs/world-engine/world"
	"github.com/argus-labs/world-engine/world/session"
)

type Racer struct{ Side, X int32 }
type Local struct {
	ID   world.ID
	Side int32
}
type Prize struct{ Winner int32 }
type Join struct{}
type Move struct{ Direction int32 }

type Game struct {
	Roster *session.Roster
	Racers world.SyncMap[world.ID, Racer]
	Local  world.SyncPlayer[Local]
	Prize  world.SyncVar[Prize]
	Joins  session.PlayerCommand[Join]
	Moves  session.PlayerCommand[Move]
}

// New registers the arena stores, messages, and player roster on reg.
func New(reg *world.Registry) *Game {
	roster := session.NewRoster(reg, session.WithGrace(5*time.Second))

	g := &Game{
		Roster: roster,
		Racers: world.NewSyncMap[world.ID, Racer](reg, "game.Racer"),
		Local:  world.NewSyncPlayer[Local](reg, "game.Local"),
		Prize:  world.NewSyncVar[Prize](reg, "game.Prize"),
		Joins:  session.NewPlayerCommand[Join](reg, roster, "game.Join"),
		Moves:  session.NewPlayerCommand[Move](reg, roster, "game.Move"),
	}

	roster.OnLeave(func(_ *world.Context, id world.ID, player world.Identity) {
		g.Racers.Delete(id)
		g.Local.Delete(player)
	})

	return g
}

func (g *Game) Update(ctx *world.Context) {
	g.Roster.Process(ctx)

	for id, cmd := range g.Joins.All(ctx) {
		g.join(id, cmd)
	}

	for id, cmd := range g.Moves.All(ctx) {
		g.move(id, cmd)
	}
}

func (g *Game) join(id world.ID, cmd world.Cmd[Join]) {
	if g.Racers.Has(id) {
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

	g.Racers.Set(id, Racer{Side: side, X: x})
	g.Local.Set(cmd.Sender, Local{ID: id, Side: side})
}

func (g *Game) move(id world.ID, cmd world.Cmd[Move]) {
	racer, ok := g.Racers.Get(id)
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

	g.Racers.Set(id, racer)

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
