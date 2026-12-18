package world_test

import (
	"testing"

	"github.com/argus-labs/world-engine/world"
)

// game is a test game whose every hook is a func field.
type game struct {
	init    func(ctx *world.Context)
	update  func(ctx *world.Context)
	restore func(ctx *world.Context)
	closeFn func() error
}

func (g *game) Init(ctx *world.Context) {
	if g.init != nil {
		g.init(ctx)
	}
}

func (g *game) Update(ctx *world.Context) {
	if g.update != nil {
		g.update(ctx)
	}
}

func (g *game) OnRestore(ctx *world.Context) {
	if g.restore != nil {
		g.restore(ctx)
	}
}

func (g *game) Close() error {
	if g.closeFn != nil {
		return g.closeFn()
	}

	return nil
}

// newWorld builds a world whose game build registers stores on.
func newWorld(t testing.TB, build func(reg *world.Registry, g *game), opts ...world.Options) (*world.World, *game) {
	t.Helper()

	g := &game{}

	w, err := world.New(world.MakeFactory(func(reg *world.Registry) *game {
		if build != nil {
			build(reg, g)
		}

		return g
	}), opts...)
	if err != nil {
		t.Fatalf("world.New: %v", err)
	}

	return w, g
}

// tick runs one tick without inputs and fails the test on error.
func tick(t testing.TB, w *world.World) world.TickResult {
	t.Helper()

	res, err := w.Tick()
	if err != nil {
		t.Fatalf("Tick: %v", err)
	}

	return res
}

// do runs fn through World.Do and fails the test on error.
func do(t testing.TB, w *world.World, fn func(ctx *world.Context)) {
	t.Helper()

	if err := w.Do(fn); err != nil {
		t.Fatalf("Do: %v", err)
	}
}

// load loads src into w and fails the test on error.
func load(t testing.TB, w *world.World, src world.StateSource) {
	t.Helper()

	if err := w.Load(src); err != nil {
		t.Fatalf("Load: %v", err)
	}
}

type Pos struct {
	X, Y int
}

type Bag struct {
	Items []int
	Tags  map[string]int
}

type Score struct {
	N int
}

type Counter struct {
	N int
}
