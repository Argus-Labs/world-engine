package world_test

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/argus-labs/world-engine/world"
)

func TestInitRunsAtTheTopOfTheFirstTick(t *testing.T) {
	t.Parallel()

	var log []string

	w, g := newWorld(t, nil)
	g.init = func(ctx *world.Context) { log = append(log, "init@"+fmt.Sprint(ctx.Tick)) }
	g.update = func(ctx *world.Context) { log = append(log, "update@"+fmt.Sprint(ctx.Tick)) }

	if !w.InitPending() || w.TickNum() != 0 {
		t.Fatalf("fresh world: InitPending %v, tick %d", w.InitPending(), w.TickNum())
	}

	if len(log) != 0 {
		t.Fatalf("New ran game code: %v", log)
	}

	tick(t, w)
	tick(t, w)

	if want := []string{"init@1", "update@1", "update@2"}; !slices.Equal(log, want) {
		t.Fatalf("got %v, want %v", log, want)
	}

	if w.InitPending() {
		t.Fatal("InitPending after the first tick")
	}
}

func TestResetWipesTheRunAndRunsInitAgain(t *testing.T) {
	t.Parallel()

	var (
		log     []string
		pos     world.Table[Pos]
		score   world.Var[Score]
		forever world.Var[Counter]
		first   world.Entity
	)

	w, g := newWorld(t, func(reg *world.Registry, _ *game) {
		pos = world.NewTable[Pos](reg, "test.Pos", world.Public)
		score = world.NewVar[Score](reg, "test.Score", world.Public)
		forever = world.NewVar[Counter](reg, "test.Forever", world.PerWorld)

		reg.OnReset(func() { log = append(log, "onreset") })
	})
	g.init = func(ctx *world.Context) {
		log = append(log, "init@"+fmt.Sprint(ctx.Tick))
		first = ctx.Entities.Spawn("p:a")
		pos.Set(first, Pos{X: 1})
		score.Set(Score{N: 5})
		forever.Update(func(c *Counter) { c.N++ })
	}

	tick(t, w)

	g.update = func(ctx *world.Context) { ctx.Reset() }
	res := tick(t, w)

	if !res.Changes.Reset || !slices.Equal(res.Changes.Destroyed, []world.Entity{first}) {
		t.Fatalf("reset tick: Reset %v, Destroyed %v", res.Changes.Reset, res.Changes.Destroyed)
	}

	if len(res.Changes.Tables) != 1 || !slices.Equal(res.Changes.Tables[0].Deleted, []world.Entity{first}) {
		t.Fatalf("reset tick tables: %+v", res.Changes.Tables)
	}

	if len(res.Changes.Vars) != 1 || res.Changes.Vars[0].Name != "test.Score" {
		t.Fatalf("reset tick vars: %+v", res.Changes.Vars)
	}

	if !w.InitPending() || pos.Len() != 0 || score.Get().N != 0 || forever.Get().N != 1 {
		t.Fatalf("after reset: pending %v, rows %d, score %d, forever %d",
			w.InitPending(), pos.Len(), score.Get().N, forever.Get().N)
	}

	g.update = nil

	tick(t, w)

	if want := []string{"init@1", "onreset", "init@3"}; !slices.Equal(log, want) {
		t.Fatalf("got %v, want %v", log, want)
	}

	if forever.Get().N != 2 || pos.Len() != 1 {
		t.Fatalf("after the second Init: forever %d, rows %d", forever.Get().N, pos.Len())
	}
}

func TestInitPendingSurvivesViewAndLoad(t *testing.T) {
	t.Parallel()

	inits := 0
	build := func(_ *world.Registry, g *game) {
		g.init = func(*world.Context) { inits++ }
	}

	a, ga := newWorld(t, build)
	tick(t, a)

	ga.update = func(ctx *world.Context) { ctx.Reset() }

	tick(t, a)

	b, _ := newWorld(t, build)
	load(t, b, a.View())

	if inits != 1 {
		t.Fatalf("Load ran Init: %d inits", inits)
	}

	if !b.InitPending() || b.TickNum() != 2 {
		t.Fatalf("restored: pending %v, tick %d", b.InitPending(), b.TickNum())
	}

	tick(t, b)

	if inits != 2 || b.InitPending() {
		t.Fatalf("after the restored tick: %d inits, pending %v", inits, b.InitPending())
	}
}

func TestRestoreHooksRunInOrderBeforeTheGame(t *testing.T) {
	t.Parallel()

	var log []string

	build := func(reg *world.Registry, g *game) {
		reg.OnRestore(func(ctx *world.RestoreContext) { log = append(log, "first@"+fmt.Sprint(ctx.Tick)) })
		reg.OnRestore(func(*world.RestoreContext) { log = append(log, "second") })

		g.restore = func(ctx *world.Context) { log = append(log, "game@"+fmt.Sprint(ctx.Tick)) }
		g.init = func(*world.Context) { log = append(log, "init") }
	}

	a, _ := newWorld(t, build)
	tick(t, a)
	tick(t, a)

	log = nil
	b, _ := newWorld(t, build)
	load(t, b, a.View())

	if want := []string{"first@2", "second", "game@2"}; !slices.Equal(log, want) {
		t.Fatalf("got %v, want %v", log, want)
	}
}

func TestRestoreHookWritesCommitSilently(t *testing.T) {
	t.Parallel()

	var (
		pos  world.Table[Pos]
		dead []world.Entity
	)

	build := func(reg *world.Registry, _ *game) {
		pos = world.NewTable[Pos](reg, "test.Pos", world.Public)

		reg.OnDestroy(func(e world.Entity) { dead = append(dead, e) })
		reg.OnRestore(func(ctx *world.RestoreContext) {
			for e := range ctx.Entities.OwnedBy("p:gone") {
				ctx.Entities.Destroy(e)
			}
		})
	}

	a, _ := newWorld(t, build)

	var gone, kept world.Entity

	do(t, a, func(ctx *world.Context) {
		gone = ctx.Entities.Spawn("p:gone")
		kept = ctx.Entities.Spawn("p:kept")

		pos.Set(gone, Pos{X: 1})
		pos.Set(kept, Pos{X: 2})
	})

	b, _ := newWorld(t, build)
	load(t, b, a.View())

	if !slices.Equal(dead, []world.Entity{gone}) || pos.Has(gone) || !pos.Has(kept) {
		t.Fatalf("destroyed %v; gone has row %v, kept has row %v", dead, pos.Has(gone), pos.Has(kept))
	}

	if b.View().FreeList()[0] != gone.Index() {
		t.Fatalf("the destroyed slot was not freed: %v", b.View().FreeList())
	}

	res := tick(t, b)
	if len(res.Changes.Destroyed) != 0 || len(res.Changes.Tables) != 0 {
		t.Fatalf("the restore's changes leaked into the next tick: %+v", res.Changes)
	}
}

func TestCloseCallsTheGameOnce(t *testing.T) {
	t.Parallel()

	closes := 0
	w, g := newWorld(t, nil)
	g.closeFn = func() error {
		closes++
		return nil
	}

	if err := w.Close(); err != nil {
		t.Fatal(err)
	}

	if err := w.Close(); err != nil {
		t.Fatal(err)
	}

	if closes != 1 {
		t.Fatalf("%d closes", closes)
	}

	if _, err := w.Tick(); !errors.Is(err, world.ErrClosed) {
		t.Fatalf("Tick after Close: %v", err)
	}
}

func TestContextTime(t *testing.T) {
	t.Parallel()

	genesis := time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)
	wall := time.Date(2031, 1, 1, 0, 0, 0, 0, time.UTC)

	var sim, walls []time.Time

	w, g := newWorld(t, nil, world.Options{TickRate: 10, Genesis: genesis})
	g.update = func(ctx *world.Context) {
		sim = append(sim, ctx.SimTime())
		walls = append(walls, ctx.WallTime())

		if ctx.Interval() != 100*time.Millisecond || ctx.Ticks(150*time.Millisecond) != 2 || ctx.Ticks(0) != 0 ||
			ctx.Plus(time.Second) != ctx.Tick+10 {
			t.Errorf("tick arithmetic: interval %v, ticks %d", ctx.Interval(), ctx.Ticks(150*time.Millisecond))
		}
	}

	tick(t, w)

	if _, err := w.TickAt(wall); err != nil {
		t.Fatal(err)
	}

	if !sim[0].Equal(genesis.Add(100*time.Millisecond)) || !sim[1].Equal(genesis.Add(200*time.Millisecond)) {
		t.Fatalf("SimTime %v", sim)
	}

	if !walls[0].Equal(sim[0]) || !walls[1].Equal(wall) {
		t.Fatalf("WallTime %v", walls)
	}

	if w.Interval() != 100*time.Millisecond {
		t.Fatalf("Interval %v", w.Interval())
	}
}

type recorder struct {
	calls []string
	panic bool
}

func (r *recorder) TickBegin(n world.TickNum) { r.calls = append(r.calls, "begin "+fmt.Sprint(n)) }
func (r *recorder) PhaseBegin(name string)    { r.calls = append(r.calls, "phase "+name) }
func (r *recorder) PhaseEnd(name string)      { r.calls = append(r.calls, "end "+name) }
func (r *recorder) CommitBegin()              { r.calls = append(r.calls, "commit") }

func (r *recorder) CommitEnd() {
	r.calls = append(r.calls, "committed")

	if r.panic {
		panic("observer")
	}
}

func (r *recorder) TickEnd(n world.TickNum, o world.TickOutcome) {
	r.calls = append(r.calls, "tickend "+fmt.Sprint(n)+" "+o.String())
}

func TestObserverSeesPhasesAndCommits(t *testing.T) {
	t.Parallel()

	obs := &recorder{panic: true}
	w, g := newWorld(t, nil, world.Options{Observer: obs})
	g.update = func(ctx *world.Context) {
		ctx.Phase("outer", func() {
			ctx.Phase("inner", func() {})
		})
	}

	tick(t, w)

	want := []string{"begin 1", "phase outer", "phase inner", "end inner", "end outer", "commit", "committed",
		"tickend 1 committed"}
	if !slices.Equal(obs.calls, want) {
		t.Fatalf("got %v\nwant %v", obs.calls, want)
	}

	if n, v := w.ObserverPanics(); n != 1 || v != "observer" {
		t.Fatalf("observer panics: %d %v", n, v)
	}

	obs.calls = nil
	g.update = func(ctx *world.Context) { ctx.Phase("boom", func() { panic("x") }) }

	if _, err := w.Tick(); err == nil {
		t.Fatal("no error")
	}

	if panicked := []string{"begin 2", "phase boom", "tickend 2 panicked"}; !slices.Equal(obs.calls, panicked) {
		t.Fatalf("got %v, want %v", obs.calls, panicked)
	}
}

func TestPanicIsAttributedToItsPhaseAndHalts(t *testing.T) {
	t.Parallel()

	sentinel := errors.New("sentinel")

	var pos world.Table[Pos]

	w, g := newWorld(t, func(reg *world.Registry, _ *game) {
		pos = world.NewTable[Pos](reg, "test.Pos")
	})
	tick(t, w)

	g.update = func(ctx *world.Context) {
		pos.Set(ctx.Entities.Spawn(""), Pos{})
		ctx.Phase("outer", func() {
			ctx.Phase("inner", func() { panic(sentinel) })
		})
	}

	res, err := w.Tick()

	var pe *world.PanicError
	if !errors.As(err, &pe) || pe.Phase != "inner" || len(pe.Stack) == 0 {
		t.Fatalf("got %v", err)
	}

	if !errors.Is(err, world.ErrTickPanicked) || !errors.Is(err, sentinel) || res.Tick != 0 {
		t.Fatalf("errors.Is: %v, result %+v", err, res)
	}

	if w.TickNum() != 1 || w.Halted() == nil {
		t.Fatalf("tick %d, halted %v", w.TickNum(), w.Halted())
	}

	g.update = nil

	if _, err := w.Tick(); !errors.Is(err, world.ErrHalted) || !errors.Is(err, world.ErrTickPanicked) {
		t.Fatalf("Tick after a panic: %v", err)
	}

	if err := w.Do(func(*world.Context) {}); !errors.Is(err, world.ErrHalted) {
		t.Fatalf("Do after a panic: %v", err)
	}

	// A fresh state brings the world back.
	fresh, _ := newWorld(t, func(reg *world.Registry, _ *game) { world.NewTable[Pos](reg, "test.Pos") })
	load(t, w, fresh.View())

	if w.Halted() != nil || pos.Len() != 0 {
		t.Fatalf("after Load: halted %v, rows %d", w.Halted(), pos.Len())
	}

	tick(t, w)
}

func TestPanicPhases(t *testing.T) {
	t.Parallel()

	cases := map[string]func(w *world.World, g *game) error{
		"init": func(w *world.World, g *game) error {
			g.init = func(*world.Context) { panic("x") }
			_, err := w.Tick()

			return err
		},
		"update": func(w *world.World, g *game) error {
			g.update = func(*world.Context) { panic("x") }
			_, err := w.Tick()

			return err
		},
		"do": func(w *world.World, _ *game) error {
			return w.Do(func(*world.Context) { panic("x") })
		},
		"restore": func(w *world.World, g *game) error {
			g.restore = func(*world.Context) { panic("x") }
			other, _ := newWorld(t, nil)

			return w.Load(other.View())
		},
		"reset": func(w *world.World, g *game) error {
			g.update = func(ctx *world.Context) { ctx.Reset() }
			_, err := w.Tick()

			return err
		},
	}

	for phase, run := range cases {
		t.Run(phase, func(t *testing.T) {
			t.Parallel()

			w, g := newWorld(t, func(reg *world.Registry, _ *game) {
				reg.OnReset(func() { panic("x") })
			})

			var pe *world.PanicError
			if err := run(w, g); !errors.As(err, &pe) || pe.Phase != phase {
				t.Fatalf("got %v, want phase %q", err, phase)
			}

			if w.Halted() == nil {
				t.Fatal("not halted")
			}
		})
	}
}

func TestWritesOutsideATickPanic(t *testing.T) {
	t.Parallel()

	var (
		pos   world.Table[Pos]
		score world.Var[Score]
	)

	w, g := newWorld(t, func(reg *world.Registry, _ *game) {
		pos = world.NewTable[Pos](reg, "test.Pos")
		score = world.NewVar[Score](reg, "test.Score")
	})

	var ents world.Entities

	g.update = func(ctx *world.Context) { ents = ctx.Entities }

	tick(t, w)

	for name, write := range map[string]func(){
		"Table.Set":      func() { pos.Set(1, Pos{}) },
		"Table.Mut":      func() { pos.Mut(1) },
		"Table.Delete":   func() { pos.Delete(1) },
		"Var.Set":        func() { score.Set(Score{}) },
		"Var.Mut":        func() { score.Mut() },
		"Entities.Spawn": func() { ents.Spawn("") },
	} {
		func() {
			defer func() {
				if r := recover(); r == nil || !strings.Contains(r.(string), name) {
					t.Errorf("%s outside a tick: recovered %v", name, r)
				}
			}()

			write()
		}()
	}

	// Reads are fine.
	_ = score.Get()
	_ = pos.Len()
}

func TestReentrantCallsAreRefused(t *testing.T) {
	t.Parallel()

	var errs []error

	w, g := newWorld(t, nil)
	g.update = func(*world.Context) {
		_, err := w.Tick()
		errs = append(errs, err, w.Do(func(*world.Context) {}), w.Load(w.View()), w.Close())
	}

	tick(t, w)

	for i, err := range errs {
		if !errors.Is(err, world.ErrBusy) {
			t.Errorf("call %d: %v", i, err)
		}
	}
}

func TestRequestReset(t *testing.T) {
	t.Parallel()

	resets := 0
	w, _ := newWorld(t, func(reg *world.Registry, _ *game) {
		reg.OnReset(func() { resets++ })
	})
	tick(t, w)

	w.RequestReset()

	if res := tick(t, w); !res.Changes.Reset || resets != 1 || !w.InitPending() {
		t.Fatalf("Reset %v, resets %d, pending %v", res.Changes.Reset, resets, w.InitPending())
	}

	if res := tick(t, w); res.Changes.Reset || resets != 1 {
		t.Fatalf("second tick: Reset %v, resets %d", res.Changes.Reset, resets)
	}
}

func TestNewRefusesBadArguments(t *testing.T) {
	t.Parallel()

	if _, err := world.New(nil); !errors.Is(err, world.ErrNoGame) {
		t.Errorf("nil factory: %v", err)
	}

	if _, err := world.New(func(*world.Registry) world.Game { return nil }); !errors.Is(err, world.ErrNoGame) {
		t.Errorf("nil game: %v", err)
	}

	typedNil := world.MakeFactory(func(*world.Registry) *game { return nil })
	if _, err := world.New(typedNil); !errors.Is(err, world.ErrNoGame) {
		t.Errorf("typed nil game: %v", err)
	}

	ok := world.MakeFactory(func(*world.Registry) *game { return &game{} })
	if _, err := world.New(ok, world.Options{}, world.Options{}); !errors.Is(err, world.ErrInvalidOptions) {
		t.Errorf("two Options: %v", err)
	}

	if _, err := world.New(ok, world.Options{TickRate: -1}); !errors.Is(err, world.ErrInvalidTickRate) {
		t.Errorf("bad tick rate: %v", err)
	}

	if _, err := world.TickInterval(world.MaxTickRate + 1); !errors.Is(err, world.ErrInvalidTickRate) {
		t.Errorf("TickInterval: %v", err)
	}
}

func TestRegistryClosesAfterNew(t *testing.T) {
	t.Parallel()

	var kept *world.Registry

	newWorld(t, func(reg *world.Registry, _ *game) { kept = reg })

	defer func() {
		if recover() == nil {
			t.Fatal("registering after New did not panic")
		}
	}()

	world.NewTable[Pos](kept, "late.Pos")
}

func TestDefinition(t *testing.T) {
	t.Parallel()

	factory := world.MakeFactory(func(*world.Registry) *game { return &game{} })

	var ran world.Definition

	def := world.Define(factory, world.Options{TickRate: 5}, func(d world.Definition) { ran = d })

	w, err := world.NewDefinition(def)
	if err != nil || w.Interval() != 200*time.Millisecond || def.Options().TickRate != 5 || def.Factory() == nil {
		t.Fatalf("NewDefinition: %v", err)
	}

	world.Main(def)

	if ran.Options().TickRate != 5 {
		t.Fatal("Main did not call the entry point")
	}
}
