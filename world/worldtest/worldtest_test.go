package worldtest_test

import (
	"errors"
	"fmt"
	"testing"

	"github.com/argus-labs/world-engine/world"
	"github.com/argus-labs/world-engine/world/worldtest"
)

type body struct {
	X, HP int32
}

type inventory struct {
	Items map[string]int32
	Log   []string
}

type tally struct {
	Moves int64
}

type move struct {
	DX int32
}

type join struct {
	Who world.Identity
}

type leave struct {
	Who world.Identity
}

type moved struct {
	Who world.Identity
	X   int32
}

type heal struct {
	Who world.Entity
}

type receipt struct {
	Moves int64
}

// arena is a small game with players that join, move, and heal after a delay.
type arena struct {
	bodies   world.Table[body]
	inv      world.Table[inventory]
	tally    world.Var[tally]
	heals    world.Timers[heal]
	receipts world.Outbox[receipt]
	moved    world.Event[moved]
	moves    world.Command[move]
	joins    world.Input[join]
	leaves   world.Input[leave]

	// byOwner is ephemeral: rebuilt on restore.
	byOwner  map[world.Identity]world.Entity
	restores int
}

func newArena(reg *world.Registry) *arena {
	g := &arena{
		bodies:   world.NewTable[body](reg, "arena.Body", world.Public),
		inv:      world.NewTable[inventory](reg, "arena.Inventory", world.Owner),
		tally:    world.NewVar[tally](reg, "arena.Tally", world.Public),
		heals:    world.NewTimers[heal](reg, "arena.Heal"),
		receipts: world.NewOutbox[receipt](reg, "arena.Receipt"),
		moved:    world.NewEvent[moved](reg, "arena.Moved"),
		moves:    world.NewCommand[move](reg, "arena.Move"),
		joins:    world.NewInput[join](reg, "arena.Join"),
		leaves:   world.NewInput[leave](reg, "arena.Leave"),
		byOwner:  make(map[world.Identity]world.Entity),
	}

	reg.OnRestore(func(ctx *world.RestoreContext) {
		g.restores++
		clear(g.byOwner)

		for e := range g.bodies.All() {
			g.byOwner[ctx.Entities.Owner(e)] = e
		}
	})

	return g
}

func (g *arena) Update(ctx *world.Context) {
	for in := range g.joins.All(ctx) {
		e := ctx.Entities.Spawn(in.Body.Who)
		g.bodies.Set(e, body{HP: 10})
		g.inv.Set(e, inventory{Items: map[string]int32{"potion": 1}})
		g.byOwner[in.Body.Who] = e
	}

	for in := range g.leaves.All(ctx) {
		ctx.Entities.Destroy(g.byOwner[in.Body.Who])
		delete(g.byOwner, in.Body.Who)
	}

	for cmd := range g.moves.All(ctx) {
		e, ok := g.byOwner[cmd.Sender]
		if !ok {
			cmd.Reject("not joined")
			continue
		}

		b := g.bodies.Mut(e)
		b.X += cmd.Body.DX
		b.HP--
		g.moved.Broadcast(ctx, moved{Who: cmd.Sender, X: b.X})
		g.heals.After(ctx, 3, heal{Who: e})
		g.inv.Update(e, func(inv *inventory) { inv.Log = append(inv.Log, fmt.Sprint("moved ", cmd.Body.DX)) })

		g.tally.Update(func(t *tally) { t.Moves++ })

		if g.tally.Get().Moves%4 == 0 {
			if err := g.receipts.PostDurable(ctx, "arena.bank", receipt{Moves: g.tally.Get().Moves}); err != nil {
				cmd.Fail(err)
			}
		}
	}

	for h := range g.heals.Fire(ctx) {
		g.bodies.Update(h.Who, func(b *body) { b.HP++ })
	}
}

func factory() world.Factory {
	return world.MakeFactory(newArena)
}

func connectOpts() worldtest.Option {
	return worldtest.WithConnectInputs(
		func(id world.Identity) any { return join{Who: id} },
		func(id world.Identity) any { return leave{Who: id} },
	)
}

func TestSendTickAndReplies(t *testing.T) {
	t.Parallel()

	w := worldtest.New(t, factory(), connectOpts())

	alice := w.Connect("alice")
	bob := w.Player("bob")

	ok := w.Send(alice, move{DX: 2})
	rejected := w.Send(bob, move{DX: 1})
	w.Tick()

	if err := ok.Err(); err != nil {
		t.Fatalf("alice's move: %v", err)
	}

	if r := rejected.Reply(); r.Code != world.CodeRejected || r.Message != "not joined" {
		t.Fatalf("bob's move: %+v", r)
	}

	if ev := worldtest.Events[moved](w); len(ev) != 1 || ev[0].Who != alice || ev[0].X != 2 {
		t.Fatalf("events = %+v", ev)
	}

	if r := w.SendAndTick(alice, move{DX: 3}); !r.OK() {
		t.Fatalf("second move: %+v", r)
	}

	g := worldtest.Game[*arena](w)
	if b, _ := g.bodies.Get(g.byOwner[alice]); b.X != 5 || b.HP != 8 {
		t.Fatalf("body = %+v", b)
	}

	if !w.Online(alice) || w.Online(bob) {
		t.Fatal("online state")
	}

	w.Disconnect(alice)
	w.Tick()

	if g.bodies.Len() != 0 || len(w.Changes().Destroyed) != 1 {
		t.Fatalf("after leave: %d bodies, destroyed %v", g.bodies.Len(), w.Changes().Destroyed)
	}
}

func TestDoAndOutbox(t *testing.T) {
	t.Parallel()

	w := worldtest.New(t, factory(), connectOpts())
	alice := w.Connect("alice")
	w.Tick()

	for range 4 {
		w.Send(alice, move{DX: 1})
	}

	w.Tick()

	posted := worldtest.Posted[receipt](w)
	if len(posted) != 1 || posted[0].Body.Moves != 4 || posted[0].To != "arena.bank" {
		t.Fatalf("posted = %+v", posted)
	}

	if !w.Last().SnapshotNeeded {
		t.Fatal("a durable post did not ask for a snapshot")
	}

	if got := worldtest.Outbox[receipt](w); len(got) != 1 {
		t.Fatalf("outbox = %+v", got)
	}

	w.Ack(posted[0].ID)

	if got := worldtest.Outbox[receipt](w); len(got) != 0 {
		t.Fatalf("outbox after ack = %+v", got)
	}

	w.Do(func(*world.Context) {
		worldtest.Game[*arena](w).tally.Set(tally{Moves: 100})
	})

	if worldtest.Game[*arena](w).tally.Get().Moves != 100 {
		t.Fatal("Do did not commit")
	}
}

func TestRestoreContinuesTheSameState(t *testing.T) {
	t.Parallel()

	w := worldtest.New(t, factory(), connectOpts())
	alice, bob := w.Connect("alice"), w.Connect("bob")
	w.Tick()

	for i := range 6 {
		w.Send(alice, move{DX: int32(i)})
		w.Send(bob, move{DX: -1})
		w.Tick()
	}

	before := w.SnapshotHash()
	old := worldtest.Game[*arena](w)

	w.Restore()

	g := worldtest.Game[*arena](w)
	if g == old || g.restores != 1 || len(g.byOwner) != 2 {
		t.Fatalf("restored game: same %v, restores %d, byOwner %v", g == old, g.restores, g.byOwner)
	}

	if w.SnapshotHash() != before {
		t.Fatal("the restored world's snapshot differs")
	}

	// The restored world keeps going: heals fire from the restored timers.
	w.Send(alice, move{DX: 1})
	w.TickN(4)

	if b, _ := g.bodies.Get(g.byOwner[alice]); b.X != 16 {
		t.Fatalf("alice = %+v", b)
	}
}

func TestSnapshotHashTracksState(t *testing.T) {
	t.Parallel()

	a := worldtest.New(t, factory(), connectOpts())
	b := worldtest.New(t, factory(), connectOpts())

	for _, w := range []*worldtest.W{a, b} {
		w.Connect("alice")
		w.Tick()
		w.SendAndTick(w.Player("alice"), move{DX: 1})
	}

	if a.SnapshotHash() != b.SnapshotHash() {
		t.Fatal("the same inputs gave different hashes")
	}

	a.SendAndTick(a.Player("alice"), move{DX: 1})
	b.SendAndTick(b.Player("alice"), move{DX: 2})

	if a.SnapshotHash() == b.SnapshotHash() {
		t.Fatal("different states hashed the same")
	}
}

func TestFuzzRestore(t *testing.T) {
	t.Parallel()

	steps := func(w *worldtest.W, i int) {
		if i == 0 {
			w.Connect("alice")
			w.Connect("bob")
		}

		if i%3 == 1 {
			w.Send(w.Player("alice"), move{DX: int32(i)})
		}

		if i%5 == 2 {
			w.Send(w.Player("bob"), move{DX: -int32(i)})
		}

		if i == 20 {
			w.Disconnect(w.Player("bob"))
		}

		w.Tick()

		if i%7 == 6 {
			for _, p := range worldtest.Outbox[receipt](w) {
				w.Ack(p.ID)
			}
		}
	}

	worldtest.FuzzRestore(t, factory(), 30, steps, connectOpts())
	worldtest.FuzzRestore(t, factory(), 10, steps, connectOpts(), worldtest.RestorePoints(3))
}

// leaky keeps a counter in Go memory that its restore hook resets to zero, which the durable var
// it mirrors into then shows: drift.
type leaky struct {
	n     world.Var[tally]
	count int64
}

func TestFuzzRestoreCatchesDrift(t *testing.T) {
	t.Parallel()

	f := world.MakeFactory(func(reg *world.Registry) *leaky {
		g := &leaky{n: world.NewVar[tally](reg, "leaky.N")}
		reg.OnRestore(func(*world.RestoreContext) { g.count = 0 })

		return g
	})

	step := func(w *worldtest.W, _ int) { w.Tick() }

	rec := &fakeTB{TB: t}
	worldtest.FuzzRestore(rec, f, 6, step)

	if !rec.failed {
		t.Fatal("FuzzRestore did not notice that the game's state drifts after a restore")
	}

	rec = &fakeTB{TB: t}
	worldtest.FuzzRestore(rec, f, 6, step, worldtest.AllowRestoreDrift())

	if rec.failed {
		t.Fatalf("AllowRestoreDrift still failed: %v", rec.msgs)
	}
}

func (g *leaky) Update(*world.Context) {
	g.count++
	g.n.Set(tally{Moves: g.count})
}

// fakeTB records failures instead of failing the test.
type fakeTB struct {
	testing.TB

	failed bool
	msgs   []string
}

func (f *fakeTB) Errorf(format string, args ...any) {
	f.failed = true
	f.msgs = append(f.msgs, fmt.Sprintf(format, args...))
}

func (f *fakeTB) Helper() {}

func (f *fakeTB) Logf(string, ...any) {}

func TestTickErrReportsPanics(t *testing.T) {
	t.Parallel()

	f := world.MakeFactory(func(reg *world.Registry) *panicky {
		return &panicky{moves: world.NewCommand[move](reg, "p.Move")}
	})

	w := worldtest.New(t, f)
	p := w.Send(w.Player("a"), move{DX: 1})

	_, err := w.TickErr()

	var pe *world.PanicError
	if !errors.As(err, &pe) || !errors.Is(p.Err(), world.ErrTickPanicked) {
		t.Fatalf("err = %v, pending = %v", err, p.Err())
	}
}

type panicky struct {
	moves world.Command[move]
}

func (g *panicky) Update(ctx *world.Context) {
	for range g.moves.All(ctx) {
		panic("boom")
	}
}
