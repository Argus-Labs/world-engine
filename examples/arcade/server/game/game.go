// Package game runs two independent arcade games. Each session owns one board or glider.
package game

import (
	"time"

	"github.com/argus-labs/world-engine/world"
	"github.com/argus-labs/world-engine/world/session"
)

//world:game
func Modules() []world.ModuleDef {
	return []world.ModuleDef{session.Module(), session.Players(5 * time.Second), world.Module("game",
		world.Component[Flight](world.Owner), world.Component[Garden](world.Owner),
		world.Command[Play](), world.Command[Steer](), world.Command[Tap](),
		world.Event[Gate](world.To(func(g Gate) world.Identity { return g.Player })),
		world.System(Lobby{}), world.System(Fly{}), world.System(Grow{}),
	)}
}

type Play struct{ Puzzle bool }
type Lobby struct {
	Joined  session.PlayerCmds[Play]
	Flights world.Write[Flight]
	Gardens world.Write[Garden]
}

func (s Lobby) Run(world.Tick) {
	s.Joined.Each(func(e world.Entity, play Play) error {
		if play.Puzzle {
			s.Flights.Delete(e)
			s.Gardens.Set(e, newGarden())
		} else {
			s.Gardens.Delete(e)
			s.Flights.Set(e, Flight{Target: -1})
		}

		return nil
	})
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
	Turns   session.PlayerCmds[Steer]
	Flights world.Write[Flight]
	Gates   world.Emit[Gate]
}

func (s Fly) Run(world.Tick) {
	s.Turns.Each(func(e world.Entity, steer Steer) error {
		d := steer.Direction
		if d != 1 && d != -1 {
			return world.Reject("steer left or right")
		}

		f, ok := s.Flights.Get(e)
		if !ok || f.Done {
			return world.Reject("start a flight first")
		}

		f.Lane = max(-1, min(1, f.Lane+d))
		s.Flights.Set(e, f)

		return nil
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
	Taps    session.PlayerCmds[Tap]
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
	s.Taps.Each(func(e world.Entity, tap Tap) error {
		if tap.Cell >= 9 {
			return world.Reject("pick a flower on the board")
		}

		g, ok := s.Gardens.Get(e)
		if !ok || g.Bloom == full {
			return world.Reject("start a garden first")
		}

		g.Bloom ^= cross(tap.Cell)
		g.Moves++
		s.Gardens.Set(e, g)

		return nil
	})
}
