package world_test

import (
	"strconv"
	"sync"
	"testing"

	"github.com/argus-labs/world-engine/world"
)

// TestWorldsShareNoState runs many worlds at once, each on its own goroutine, to show the race
// detector that no state is shared between worlds.
func TestWorldsShareNoState(t *testing.T) {
	t.Parallel()

	var wg sync.WaitGroup

	for i := range 8 {
		wg.Go(func() {
			var (
				pos  world.Table[Pos]
				bags world.Table[Bag]
				hits world.Event[Score]
			)

			w, g := newWorld(t, func(reg *world.Registry, _ *game) {
				pos = world.NewTable[Pos](reg, "race.Pos", world.Public)
				bags = world.NewTable[Bag](reg, "race.Bag", world.Public)
				hits = world.NewEvent[Score](reg, "race.Hit")
			})
			g.update = func(ctx *world.Context) {
				e := ctx.Entities.Spawn(world.PlayerIdentity(strconv.Itoa(i)))
				pos.Set(e, Pos{X: int(ctx.Tick)})
				bags.Set(e, Bag{Items: []int{i}, Tags: map[string]int{"t": int(ctx.Tick)}})
				hits.Broadcast(ctx, Score{N: i})

				if ctx.Tick%3 == 0 {
					ctx.Entities.Destroy(e)
				}
			}

			for range 50 {
				if _, err := w.Tick(); err != nil {
					t.Error(err)
					return
				}
			}

			copyWorld, _ := newWorld(t, func(reg *world.Registry, _ *game) {
				world.NewTable[Pos](reg, "race.Pos", world.Public)
				world.NewTable[Bag](reg, "race.Bag", world.Public)
				world.NewEvent[Score](reg, "race.Hit")
			})

			if err := copyWorld.Load(w.View()); err != nil {
				t.Error(err)
			}
		})
	}

	wg.Wait()
}

// TestWorldMovesBetweenGoroutines drives one world from a different goroutine each tick, handing
// it over through a channel, as a host's tick loop and its management API may.
func TestWorldMovesBetweenGoroutines(t *testing.T) {
	t.Parallel()

	var pos world.Table[Pos]

	w, g := newWorld(t, func(reg *world.Registry, _ *game) {
		pos = world.NewTable[Pos](reg, "race.Pos", world.Public)
	})
	g.update = func(ctx *world.Context) { pos.Set(ctx.Entities.Spawn(""), Pos{X: int(ctx.Tick)}) }

	handoff := make(chan *world.World, 1)
	handoff <- w

	var wg sync.WaitGroup

	for range 20 {
		wg.Go(func() {
			held := <-handoff
			defer func() { handoff <- held }()

			if _, err := held.Tick(); err != nil {
				t.Error(err)
			}

			_ = held.View().Table(0).Len()
		})
	}

	wg.Wait()

	if pos.Len() != 20 {
		t.Fatalf("%d rows", pos.Len())
	}
}
