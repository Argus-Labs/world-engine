// Package game runs two independent arcade games. Each session owns one board or glider.
package game

import (
	"time"

	"github.com/argus-labs/world-engine/world"
	"github.com/argus-labs/world-engine/world/session"
)

type Play struct{ Puzzle bool }

// Sunskip. Catch eight before missing three.
type Flight struct {
	Lane, Target            int32
	Progress, Score, Misses uint32
	Done                    bool
}

type Steer struct{ Direction int32 }
type Gate struct{ Caught bool }

// Night Bloom. A move flips a flower and its orthogonal neighbors on a 3x3 board.
type Garden struct{ Bloom, Moves uint32 }
type Tap struct{ Cell uint32 }

// Game holds the stores, commands, events, and player roster of the arcade shard.
type Game struct {
	Roster  *session.Roster
	Flights world.Table[Flight]
	Gardens world.Table[Garden]
	Play    session.PlayerCommand[Play]
	Steer   session.PlayerCommand[Steer]
	Tap     session.PlayerCommand[Tap]
	Gates   world.Event[Gate]
}

// New registers the arcade shard's stores, commands, events, and session roster.
//
//world:game
func New(reg *world.Registry) *Game {
	roster := session.NewRoster(reg, session.WithGrace(5*time.Second))

	return &Game{
		Roster:  roster,
		Flights: world.NewTable[Flight](reg, "game.Flight", world.Owner),
		Gardens: world.NewTable[Garden](reg, "game.Garden", world.Owner),
		Play:    session.NewPlayerCommand[Play](reg, roster, "game.Play"),
		Steer:   session.NewPlayerCommand[Steer](reg, roster, "game.Steer"),
		Tap:     session.NewPlayerCommand[Tap](reg, roster, "game.Tap"),
		Gates:   world.NewEvent[Gate](reg, "game.Gate"),
	}
}

// Update advances both arcade games by one tick.
func (g *Game) Update(ctx *world.Context) {
	g.Roster.Process(ctx)
	g.lobby(ctx)
	g.fly(ctx)
	g.grow(ctx)
}

func (g *Game) lobby(ctx *world.Context) {
	for e, cmd := range g.Play.All(ctx) {
		if cmd.Body.Puzzle {
			g.Flights.Delete(e)
			g.Gardens.Set(e, newGarden())
		} else {
			g.Gardens.Delete(e)
			g.Flights.Set(e, Flight{Target: -1})
		}
	}
}

func (g *Game) fly(ctx *world.Context) {
	for e, cmd := range g.Steer.All(ctx) {
		d := cmd.Body.Direction
		if d != 1 && d != -1 {
			cmd.Reject("steer left or right")

			continue
		}

		f, ok := g.Flights.Get(e)
		if !ok || f.Done {
			cmd.Reject("start a flight first")

			continue
		}

		f.Lane = max(-1, min(1, f.Lane+d))
		g.Flights.Set(e, f)
	}

	course := [...]int32{-1, 1, 0, 1, -1, 0, -1, 1, 0, 1}

	for e, f := range g.Flights.All() {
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

			g.Gates.To(ctx, ctx.Entities.Owner(e), Gate{Caught: caught})

			f.Done = f.Misses == 3 || f.Score == 8
			f.Target = course[(f.Score+f.Misses)%uint32(len(course))]
		}

		g.Flights.Set(e, f)
	}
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

func (g *Game) grow(ctx *world.Context) {
	for e, cmd := range g.Tap.All(ctx) {
		if cmd.Body.Cell >= 9 {
			cmd.Reject("pick a flower on the board")

			continue
		}

		board, ok := g.Gardens.Get(e)
		if !ok || board.Bloom == full {
			cmd.Reject("start a garden first")

			continue
		}

		board.Bloom ^= cross(cmd.Body.Cell)
		board.Moves++
		g.Gardens.Set(e, board)
	}
}
