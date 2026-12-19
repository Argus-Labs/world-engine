// Package game runs Wake Relay. Up to four pilots share the same route and deadline.
package game

import (
	"bytes"
	"io"
	"time"
	"unsafe"

	"github.com/argus-labs/world-engine/world"
	"github.com/argus-labs/world-engine/world/msgpack"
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

type Helm struct {
	BoatID world.ID
	Cursor session.InputCursor
}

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
	Boats    world.SyncMap[world.ID, Skiff]
	Helms    world.SyncPlayer[Helm]
	Lagoon   world.SyncVar[Lagoon]
	Route    world.SyncVar[Course]
	Joins    session.PlayerCommand[Join]
	Drives   session.PlayerCommand[Drive]
	Claims   session.PlayerCommand[Collect]
	Restarts session.PlayerCommand[Again]
	Pickups  world.Event[Pickup]
	Finishes world.Event[Finish]

	history      physics.CircleHistory
	historyCoder *msgpack.Coder
}

// New registers the Wake Relay stores, messages, and player roster on reg.
func New(reg *world.Registry) *Game {
	roster := session.NewRoster(reg, session.WithGrace(10*time.Second), session.WithGraceOnRestore())

	coder, err := msgpack.CompileTyped[physics.CircleHistory]()
	if err != nil {
		panic(err)
	}

	g := &Game{
		Roster:       roster,
		Boats:        world.NewSyncMap[world.ID, Skiff](reg, "game.Skiff"),
		Helms:        world.NewSyncPlayer[Helm](reg, "game.Helm"),
		Lagoon:       world.NewSyncVar[Lagoon](reg, "game.Lagoon"),
		Route:        world.NewSyncVar[Course](reg, "game.Course"),
		Joins:        session.NewPlayerCommand[Join](reg, roster, "game.Join"),
		Drives:       session.NewPlayerCommand[Drive](reg, roster, "game.Drive"),
		Claims:       session.NewPlayerCommand[Collect](reg, roster, "game.Collect"),
		Restarts:     session.NewPlayerCommand[Again](reg, roster, "game.Again"),
		Pickups:      world.NewEvent[Pickup](reg, "game.Pickup"),
		Finishes:     world.NewEvent[Finish](reg, "game.Finish"),
		historyCoder: coder,
	}

	roster.OnLeave(func(_ *world.Context, id world.ID, player world.Identity) {
		g.Boats.Delete(id)
		g.Helms.Delete(player)
	})

	return g
}

// Init writes the shared lagoon chart on a fresh run.
func (g *Game) Init(*world.Context) {
	g.Lagoon.Set(defaultLagoon())
}

// Snapshot persists private roster memberships and the beacon lag-compensation history.
func (g *Game) Snapshot(w io.Writer) error {
	var rBuf bytes.Buffer
	if err := g.Roster.Encode(&rBuf); err != nil {
		return err
	}

	hBytes := g.historyCoder.Append(nil, unsafe.Pointer(&g.history))

	var out []byte

	out = msgpack.AppendArrayHeader(out, 2)
	out = msgpack.AppendBytes(out, rBuf.Bytes())
	out = msgpack.AppendBytes(out, hBytes)

	_, err := w.Write(out)

	return err
}

// Restore restores private roster memberships and beacon history from a snapshot.
func (g *Game) Restore(r io.Reader) error {
	raw, err := io.ReadAll(r)
	if err != nil {
		return err
	}

	dec := msgpack.NewReader(raw)

	n, err := dec.ReadArrayLen()
	if err != nil {
		return err
	}

	if n != 2 {
		return msgpack.ErrBadType
	}

	rBytes, err := dec.ReadBytes()
	if err != nil {
		return err
	}

	hBytes, err := dec.ReadBytes()
	if err != nil {
		return err
	}

	if err := g.Roster.Decode(bytes.NewReader(rBytes)); err != nil {
		return err
	}

	var restored physics.CircleHistory
	if err := g.historyCoder.Decode(hBytes, unsafe.Pointer(&restored)); err != nil {
		return err
	}

	g.history = restored

	return nil
}

func launch(seat uint32) Skiff {
	return Skiff{Seat: seat, X: [pilots]int32{-180, -60, 60, 180}[seat], Z: 340, Charge: 100}
}

func (g *Game) start(ctx *world.Context) {
	g.Route.Set(Course{Round: g.Route.Get().Round + 1, Goal: goals, Deadline: ctx.Plus(90 * time.Second)})
	g.history = physics.CircleHistory{}

	for id, boat := range g.Boats.All() {
		g.Boats.Set(id, launch(boat.Seat))
	}
}

func (g *Game) join(id world.ID, cmd world.Cmd[Join]) {
	if g.Boats.Has(id) {
		return
	}

	var taken [pilots]bool
	for _, boat := range g.Boats.All() {
		taken[boat.Seat] = true
	}

	for i, busy := range taken {
		if !busy {
			g.Boats.Set(id, launch(uint32(i)))
			g.Helms.Set(cmd.Sender, Helm{BoatID: id})

			return
		}
	}

	cmd.Reject("all boats are taken")
}

// Update advances the relay by one tick.
func (g *Game) Update(ctx *world.Context) {
	g.Roster.Process(ctx)

	empty := g.Boats.Len() == 0
	for id, cmd := range g.Joins.All(ctx) {
		g.join(id, cmd)
	}

	if empty && g.Boats.Len() > 0 {
		g.start(ctx)
	}

	for id, cmd := range g.Restarts.All(ctx) {
		course := g.Route.Get()
		if !g.Boats.Has(id) || course.Finished == 0 || cmd.Body.Round != course.Round {
			cmd.Reject("round in progress")

			continue
		}

		g.start(ctx)
	}

	for id, cmd := range g.Drives.All(ctx) {
		g.drive(ctx, id, cmd)
	}

	for id, cmd := range g.Claims.All(ctx) {
		g.collect(ctx, id, cmd)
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
	g.history.Record(ctx.Tick, point(course.X, course.Z), 1.35)
}

func (g *Game) drive(ctx *world.Context, id world.ID, cmd world.Cmd[Drive]) {
	course := g.Route.Get()

	boat, ok := g.Boats.Get(id)
	if !ok || cmd.Body.Round != course.Round {
		cmd.Reject("join the current round first")

		return
	}

	helm, _ := g.Helms.Get(cmd.Sender)
	lagoon := g.Lagoon.Get()

	if err := session.ApplyInputs(ctx.Tick, &helm.Cursor, 12, cmd.Body.First, cmd.Body.Steps, func(input Steering) {
		if course.Finished == 0 && ctx.Tick < course.Deadline {
			steer(&boat, input, lagoon)
		}
	}); err != nil {
		cmd.Reject(err.Error())

		return
	}

	g.Boats.Set(id, boat)
	g.Helms.Set(cmd.Sender, helm)
}

func point(x, z int32) physics.Vec2 {
	return physics.Vec2{X: float64(x) / 100, Y: float64(z) / 100}
}

func (g *Game) collect(ctx *world.Context, id world.ID, cmd world.Cmd[Collect]) {
	c := g.Route.Get()

	boat, ok := g.Boats.Get(id)
	if !ok || c.Round != cmd.Body.Round || c.Reached != cmd.Body.Gate || c.Finished != 0 || ctx.Tick >= c.Deadline {
		cmd.Reject("gate closed")

		return
	}

	past, ok := g.history.At(ctx.Tick, ctx.Interval(), cmd.Body.Viewed, 400*time.Millisecond)
	if !ok || !past.Overlaps(point(boat.X, boat.Z), .45) {
		cmd.Reject("out of reach")

		return
	}

	boat.Score++
	boat.Charge = 100
	g.Boats.Set(id, boat)

	c.Reached++
	g.Pickups.Broadcast(ctx, Pickup{Seat: boat.Seat, Gate: c.Reached, X: c.X, Z: c.Z})
	g.history = physics.CircleHistory{}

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
