// Package game runs Wake Relay. Up to four pilots share the same route and deadline.
package game

import (
	"time"

	"github.com/argus-labs/world-engine/world"
	"github.com/argus-labs/world-engine/world/physics"
	"github.com/argus-labs/world-engine/world/session"
)

//world:game
func Modules() []world.ModuleDef {
	return []world.ModuleDef{session.Module(), session.Players(10 * time.Second), world.Module("game",
		world.Component[Skiff](world.Public), world.Component[Helm](world.Owner),
		world.Singleton[Lagoon](world.Public), world.Init(chart{}),
		world.Singleton[Course](world.Public), world.Singleton[physics.CircleHistory](),
		world.Command[Join](), world.Command[Drive](), world.Command[Collect](), world.Command[Again](),
		world.Event[Pickup](), world.Event[Finish](), world.System(Relay{}),
	)}
}

const (
	goals  = 8
	pilots = 4
)

type Skiff struct {
	Seat     uint32
	X, Z     int32
	VX, VZ   int32
	Charge   int32
	Boosting bool
	Score    uint32
}

type Helm struct{ Cursor session.InputCursor }

type Course struct {
	Round    uint32
	Reached  uint32
	Goal     uint32
	X, Z     int32
	Deadline world.TickNum
	Finished world.TickNum
}

type Join struct{}
type Again struct{ Round uint32 }
type Steering struct {
	X, Z  int32
	Boost bool
}
type Drive struct {
	Round, First uint32
	Steps        world.List[Steering]
}
type Collect struct {
	Round, Gate uint32
	Viewed      world.TickNum
}
type Pickup struct {
	Order, Seat, Gate uint32
	X, Z              int32
}
type Finish struct {
	Order uint32
	Win   bool
}

type Relay struct {
	Lagoon   world.ReadSingleton[Lagoon]
	Joins    session.PlayerCmds[Join]
	Restarts session.PlayerCmds[Again]
	Drives   session.PlayerCmds[Drive]
	Claims   session.PlayerCmds[Collect]
	Boats    world.Write[Skiff]
	Helms    world.Write[Helm]
	Route    world.WriteSingleton[Course]
	History  world.WriteSingleton[physics.CircleHistory]
	Pickups  world.Emit[Pickup]
	Finishes world.Emit[Finish]
}

func launch(seat uint32) Skiff {
	return Skiff{Seat: seat, X: [pilots]int32{-180, -60, 60, 180}[seat], Z: 340, Charge: 100}
}

func (s Relay) start(t world.Tick) {
	s.Route.Set(Course{Round: s.Route.Get().Round + 1, Goal: goals, Deadline: t.Plus(90 * time.Second)})
	s.History.Set(physics.CircleHistory{})

	for e, boat := range s.Boats.All() {
		s.Boats.Set(e, launch(boat.Seat))
	}
}

func (s Relay) join(e world.Entity, _ Join) error {
	if s.Boats.Has(e) {
		return nil
	}

	var taken [pilots]bool
	for _, boat := range s.Boats.All() {
		taken[boat.Seat] = true
	}

	for i, busy := range taken {
		if !busy {
			s.Boats.Set(e, launch(uint32(i)))
			s.Helms.Set(e, Helm{})

			return nil
		}
	}

	return world.Reject("all boats are taken")
}

func (s Relay) Run(t world.Tick) {
	empty := s.Boats.Len() == 0
	s.Joins.Each(s.join)

	if empty && s.Boats.Len() > 0 {
		s.start(t)
	}

	s.Restarts.Each(func(e world.Entity, cmd Again) error {
		course := s.Route.Get()
		if !s.Boats.Has(e) || course.Finished == 0 || cmd.Round != course.Round {
			return world.Reject("round in progress")
		}

		s.start(t)

		return nil
	})
	s.Drives.Each(func(e world.Entity, drive Drive) error {
		course := s.Route.Get()
		if !s.Boats.Has(e) || drive.Round != course.Round {
			return world.Reject("join the current round first")
		}

		boat := s.Boats.Mut(e)

		return session.ApplyInputs(t, &s.Helms.Mut(e).Cursor, 12, drive.First, drive.Steps, func(input Steering) {
			if course.Finished == 0 && t.Number < course.Deadline {
				steer(boat, input, s.Lagoon.Get())
			}
		})
	})
	s.Claims.Each(func(e world.Entity, cmd Collect) error { return s.collect(t, e, cmd) })

	if s.Boats.Len() == 0 {
		return
	}

	course := s.Route.Mut()
	if course.Finished != 0 {
		return
	}

	if t.Number >= course.Deadline {
		course.Finished = t.Number

		s.Finishes.Send(Finish{Order: 2})

		return
	}

	course.X, course.Z = beacon(course.Reached, t.Number)
	s.History.Mut().Record(t, point(course.X, course.Z), 1.35)
}

func point(x, z int32) physics.Vec2 {
	return physics.Vec2{X: float64(x) / 100, Y: float64(z) / 100}
}

func (s Relay) collect(t world.Tick, e world.Entity, cmd Collect) error {
	c := s.Route.Get()

	boat, ok := s.Boats.Get(e)
	if !ok || c.Round != cmd.Round || c.Reached != cmd.Gate || c.Finished != 0 || t.Number >= c.Deadline {
		return world.Reject("gate closed")
	}

	past, ok := s.History.Mut().At(t, cmd.Viewed, 400*time.Millisecond)
	if !ok || !past.Overlaps(point(boat.X, boat.Z), .45) {
		return world.Reject("out of reach")
	}

	boat.Score++
	boat.Charge = 100
	s.Boats.Set(e, boat)

	c.Reached++
	s.Pickups.Send(Pickup{Order: 1, Seat: boat.Seat, Gate: c.Reached, X: c.X, Z: c.Z})
	s.History.Set(physics.CircleHistory{})

	if c.Reached == goals {
		c.Finished = t.Number

		s.Finishes.Send(Finish{Order: 2, Win: true})
	}

	s.Route.Set(c)

	return nil
}

func beacon(gate uint32, tick world.TickNum) (int32, int32) {
	route := [goals][2]int32{
		{310, -170},
		{-310, -535},
		{-1020, 360},
		{-70, 510},
		{1000, 420},
		{875, -525},
		{-950, -520},
		{0, 0},
	}
	p := route[gate]

	phase := int32(tick % 100)
	if phase > 50 {
		phase = 100 - phase
	}

	return p[0] + (phase-25)*5, p[1]
}
