// Package game runs Wake Relay. Up to four pilots share the same route and deadline.
package game

import (
	"time"

	"github.com/argus-labs/world-engine/world"
	"github.com/argus-labs/world-engine/world/physics"
	"github.com/argus-labs/world-engine/world/session"
)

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
	Steps        []Steering
}
type Collect struct {
	Round, Gate uint32
	Viewed      world.TickNum
}
type Pickup struct {
	Seat, Gate uint32
	X, Z       int32
}
type Finish struct {
	Win bool
}

// Game holds the stores, commands, events, and session roster of Wake Relay.
type Game struct {
	Roster   *session.Roster
	Boats    world.Table[Skiff]
	Helms    world.Table[Helm]
	Lagoon   world.Var[Lagoon]
	Route    world.Var[Course]
	History  world.Var[physics.CircleHistory]
	Joins    session.PlayerCommand[Join]
	Drives   session.PlayerCommand[Drive]
	Claims   session.PlayerCommand[Collect]
	Restarts session.PlayerCommand[Again]
	Pickups  world.Event[Pickup]
	Finishes world.Event[Finish]
}

// New registers the Wake Relay stores, messages, and player roster on reg.
//
//world:game
func New(reg *world.Registry) *Game {
	roster := session.NewRoster(reg, session.WithGrace(10*time.Second), session.WithGraceOnRestore())

	return &Game{
		Roster:   roster,
		Boats:    world.NewTable[Skiff](reg, "game.Skiff", world.Public),
		Helms:    world.NewTable[Helm](reg, "game.Helm", world.Owner),
		Lagoon:   world.NewVar[Lagoon](reg, "game.Lagoon", world.Public),
		Route:    world.NewVar[Course](reg, "game.Course", world.Public),
		History:  world.NewVar[physics.CircleHistory](reg, "game.CircleHistory"),
		Joins:    session.NewPlayerCommand[Join](reg, roster, "game.Join"),
		Drives:   session.NewPlayerCommand[Drive](reg, roster, "game.Drive"),
		Claims:   session.NewPlayerCommand[Collect](reg, roster, "game.Collect"),
		Restarts: session.NewPlayerCommand[Again](reg, roster, "game.Again"),
		Pickups:  world.NewEvent[Pickup](reg, "game.Pickup"),
		Finishes: world.NewEvent[Finish](reg, "game.Finish"),
	}
}

// Init writes the shared lagoon chart on a fresh run.
func (g *Game) Init(*world.Context) {
	g.Lagoon.Set(defaultLagoon())
}

func launch(seat uint32) Skiff {
	return Skiff{Seat: seat, X: [pilots]int32{-180, -60, 60, 180}[seat], Z: 340, Charge: 100}
}

func (g *Game) start(ctx *world.Context) {
	g.Route.Set(Course{Round: g.Route.Get().Round + 1, Goal: goals, Deadline: ctx.Plus(90 * time.Second)})
	g.History.Set(physics.CircleHistory{})

	for e, boat := range g.Boats.All() {
		g.Boats.Set(e, launch(boat.Seat))
	}
}

func (g *Game) join(e world.Entity, cmd world.Cmd[Join]) {
	if g.Boats.Has(e) {
		return
	}

	var taken [pilots]bool
	for _, boat := range g.Boats.All() {
		taken[boat.Seat] = true
	}

	for i, busy := range taken {
		if !busy {
			g.Boats.Set(e, launch(uint32(i)))
			g.Helms.Set(e, Helm{})

			return
		}
	}

	cmd.Reject("all boats are taken")
}

// Update advances the relay by one tick.
func (g *Game) Update(ctx *world.Context) {
	g.Roster.Process(ctx)

	empty := g.Boats.Len() == 0
	for e, cmd := range g.Joins.All(ctx) {
		g.join(e, cmd)
	}

	if empty && g.Boats.Len() > 0 {
		g.start(ctx)
	}

	for e, cmd := range g.Restarts.All(ctx) {
		course := g.Route.Get()
		if !g.Boats.Has(e) || course.Finished == 0 || cmd.Body.Round != course.Round {
			cmd.Reject("round in progress")

			continue
		}

		g.start(ctx)
	}

	for e, cmd := range g.Drives.All(ctx) {
		g.drive(ctx, e, cmd)
	}

	for e, cmd := range g.Claims.All(ctx) {
		g.collect(ctx, e, cmd)
	}

	if g.Boats.Len() == 0 {
		return
	}

	course := g.Route.Mut()
	if course.Finished != 0 {
		return
	}

	if ctx.Tick >= course.Deadline {
		course.Finished = ctx.Tick
		g.Finishes.Broadcast(ctx, Finish{})

		return
	}

	course.X, course.Z = beacon(course.Reached, ctx.Tick)
	g.History.Mut().Record(ctx.Tick, point(course.X, course.Z), 1.35)
}

func (g *Game) drive(ctx *world.Context, e world.Entity, cmd world.Cmd[Drive]) {
	course := g.Route.Get()

	boat, ok := g.Boats.Get(e)
	if !ok || cmd.Body.Round != course.Round {
		cmd.Reject("join the current round first")

		return
	}

	helm, _ := g.Helms.Get(e)
	lagoon := g.Lagoon.Get()

	if err := session.ApplyInputs(ctx.Tick, &helm.Cursor, 12, cmd.Body.First, cmd.Body.Steps, func(input Steering) {
		if course.Finished == 0 && ctx.Tick < course.Deadline {
			steer(&boat, input, lagoon)
		}
	}); err != nil {
		cmd.Reject(err.Error())

		return
	}

	g.Boats.Set(e, boat)
	g.Helms.Set(e, helm)
}

func point(x, z int32) physics.Vec2 {
	return physics.Vec2{X: float64(x) / 100, Y: float64(z) / 100}
}

func (g *Game) collect(ctx *world.Context, e world.Entity, cmd world.Cmd[Collect]) {
	c := g.Route.Get()

	boat, ok := g.Boats.Get(e)
	if !ok || c.Round != cmd.Body.Round || c.Reached != cmd.Body.Gate || c.Finished != 0 || ctx.Tick >= c.Deadline {
		cmd.Reject("gate closed")

		return
	}

	past, ok := g.History.Mut().At(ctx.Tick, ctx.Interval(), cmd.Body.Viewed, 400*time.Millisecond)
	if !ok || !past.Overlaps(point(boat.X, boat.Z), .45) {
		cmd.Reject("out of reach")

		return
	}

	boat.Score++
	boat.Charge = 100
	g.Boats.Set(e, boat)

	c.Reached++
	g.Pickups.Broadcast(ctx, Pickup{Seat: boat.Seat, Gate: c.Reached, X: c.X, Z: c.Z})
	g.History.Set(physics.CircleHistory{})

	if c.Reached == goals {
		c.Finished = ctx.Tick
		g.Finishes.Broadcast(ctx, Finish{Win: true})
	}

	g.Route.Set(c)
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
