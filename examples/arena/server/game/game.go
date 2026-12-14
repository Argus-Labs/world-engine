// Package game is a two-seat race to the center of a track.
package game

import (
	"time"

	"github.com/argus-labs/world-engine/pkg/world"
	"github.com/argus-labs/world-engine/pkg/world/session"
)

//world:game
func Modules() []world.ModuleDef {
	return []world.ModuleDef{session.Module(), session.Players(5 * time.Second), world.Module("game",
		world.Component[Racer](world.Public), world.Component[Local](world.Owner),
		world.Singleton[Prize](world.Public), world.Command[Join](), world.Command[Move](), world.System(Race{}),
	)}
}

type Racer struct{ Side, X int32 }
type Local struct{ Side int32 }
type Prize struct{ Winner int32 }
type Join struct{}
type Move struct{ Direction int32 }

type Race struct {
	Players world.ReadSingleton[session.Roster]
	Racers  world.Write[Racer]
	Local   world.Write[Local]
	Prize   world.WriteSingleton[Prize]
	Joins   world.Cmds[Join]
	Moves   world.Cmds[Move]
}

func (s Race) Run(world.Tick) {
	s.Joins.Each(s.join)
	s.Moves.Each(s.move)
}

func (s Race) join(cmd world.Cmd[Join]) error {
	e := s.Players.Get().Entity(cmd.Sender)
	if e.IsZero() {
		return world.Reject("session ended")
	}

	if s.Racers.Has(e) {
		return nil
	}

	if s.Racers.Len() >= 2 {
		return world.Reject("both seats taken")
	}

	side := int32(-1)

	if s.Racers.Len() == 0 {
		s.Prize.Set(Prize{})
	}

	for _, other := range s.Racers.All() {
		side = -other.Side
	}

	x := side * 3
	if s.occupied(x) {
		x = side * 4
	}

	s.Racers.Set(e, Racer{Side: side, X: x})
	s.Local.Set(e, Local{Side: side})

	return nil
}

func (s Race) move(cmd world.Cmd[Move]) error {
	e := s.Players.Get().Entity(cmd.Sender)

	racer, ok := s.Racers.Get(e)
	if !ok {
		return world.Reject("join first")
	}

	d := cmd.Body.Direction
	if d != 1 && d != -1 {
		return world.Reject("move one step")
	}

	racer.X += d
	if racer.X < -8 || racer.X > 8 || s.occupied(racer.X) {
		return world.Reject("blocked")
	}

	s.Racers.Set(e, racer)

	if racer.X == 0 && s.Prize.Get().Winner == 0 {
		s.Prize.Set(Prize{Winner: racer.Side})
	}

	return nil
}

func (s Race) occupied(x int32) bool {
	for _, racer := range s.Racers.All() {
		if racer.X == x {
			return true
		}
	}

	return false
}
