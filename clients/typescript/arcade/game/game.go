// Package game runs two independent arcade games. Each session owns one board or glider.
package game

import (
	"github.com/argus-labs/world-engine/pkg/world"
	"github.com/argus-labs/world-engine/pkg/world/session"
)

//world:game
func Modules() []world.ModuleDef {
	return []world.ModuleDef{session.Module(), world.Module("game",
		world.Component[Flight](world.Owner), world.Component[Garden](world.Owner),
		world.Command[Play](), world.Command[Steer](), world.Command[Tap](),
		world.Event[Gate](world.To(func(g Gate) world.Identity { return g.Player })),
		world.System(Lobby{}), world.System(Fly{}), world.System(Grow{}),
	)}
}

type Play struct{ Puzzle bool }
type Lobby struct {
	World   world.Entities
	Joined  world.Cmds[Play]
	Left    world.Recv[session.Disconnected]
	Started world.Recv[session.Started]
	Flights world.Write[Flight]
	Gardens world.Write[Garden]
}

func (s Lobby) Run(world.Tick) {
	if s.Started.Len() > 0 {
		for e := range s.Flights.All() {
			s.World.Destroy(e)
		}

		for e := range s.Gardens.All() {
			s.World.Destroy(e)
		}
	}

	for signal := range s.Left.All() {
		s.clear(signal.Identity)
	}

	s.Joined.Each(func(cmd world.Cmd[Play]) error {
		s.clear(cmd.Sender)

		e := s.World.Spawn(cmd.Sender)
		if cmd.Body.Puzzle {
			s.Gardens.Set(e, newGarden())
		} else {
			s.Flights.Set(e, Flight{Target: -1})
		}

		return nil
	})
}

func (s Lobby) clear(owner world.Identity) {
	for e := range s.World.OwnedBy(owner) {
		s.World.Destroy(e)
	}
}

// Sunskip. Catch eight before missing three.
type Flight struct {
	Lane, Target            int32
	Progress, Score, Misses uint32
	Done                    bool
}

type Steer struct{ Direction int32 }
type Gate struct {
	Player world.Identity
	Caught bool
}
type Fly struct {
	World   world.Entities
	Turns   world.Cmds[Steer]
	Flights world.Write[Flight]
	Gates   world.Emit[Gate]
}

func (s Fly) Run(world.Tick) {
	s.Turns.Each(func(cmd world.Cmd[Steer]) error {
		d := cmd.Body.Direction
		if d != 1 && d != -1 {
			return world.Reject("steer left or right")
		}

		for e := range s.World.OwnedBy(cmd.Sender) {
			if f, ok := s.Flights.Get(e); ok && !f.Done {
				f.Lane = max(-1, min(1, f.Lane+d))
				s.Flights.Set(e, f)

				return nil
			}
		}

		return world.Reject("start a flight first")
	})

	for e, f := range s.Flights.All() {
		if f.Done {
			continue
		}

		f.Progress += 2 + f.Score/3
		if f.Progress >= 100 {
			f.Progress = 0

			caught := f.Target == f.Lane
			if caught {
				f.Score++
			} else {
				f.Misses++
			}

			s.Gates.Send(Gate{Player: s.World.Owner(e), Caught: caught})

			f.Done = f.Misses == 3 || f.Score == 8
			course := [...]int32{-1, 1, 0, 1, -1, 0, -1, 1, 0, 1}
			f.Target = course[(f.Score+f.Misses)%uint32(len(course))]
		}

		s.Flights.Set(e, f)
	}
}

// Night Bloom. A move flips a flower and its orthogonal neighbors on a 3x3 board.
type Garden struct{ Bloom, Moves uint32 }
type Tap struct{ Cell uint32 }
type Grow struct {
	World   world.Entities
	Taps    world.Cmds[Tap]
	Gardens world.Write[Garden]
}

const full = 1<<9 - 1

func newGarden() Garden {
	return Garden{Bloom: full ^ cross(0) ^ cross(4) ^ cross(6) ^ cross(7)}
}

func cross(cell uint32) uint32 {
	center := uint32(1) << cell

	mask := center | center>>3 | center<<3
	if cell%3 != 0 {
		mask |= center >> 1
	}

	if cell%3 != 2 {
		mask |= center << 1
	}

	return mask & full
}

func (s Grow) Run(world.Tick) {
	s.Taps.Each(func(cmd world.Cmd[Tap]) error {
		if cmd.Body.Cell >= 9 {
			return world.Reject("pick a flower on the board")
		}

		for e := range s.World.OwnedBy(cmd.Sender) {
			if g, ok := s.Gardens.Get(e); ok && g.Bloom != full {
				g.Bloom ^= cross(cmd.Body.Cell)
				g.Moves++
				s.Gardens.Set(e, g)

				return nil
			}
		}

		return world.Reject("start a garden first")
	})
}
