package sync

import (
	"math"
	"reflect"
	"sync"

	"github.com/argus-labs/world-engine/world"
)

// Nearby makes a server.Options.Interest factory for a circular area around
// the viewer's first owned root with a position, in spawn order. Only roots
// with a position qualify. Children follow their root. A spectator without a
// center sees no public entities. Singletons and owner rows keep their routes.
//
// Supply the position of a component in game units. The radius must be
// positive and finite. A grid is built at most once per tick for all viewers
// of the same shard. The factory may be reused across shard instances.
func Nearby[T any](radius float64, position func(T) (x, y float64)) func(*world.World) Interest {
	if radius <= 0 || math.IsNaN(radius) || math.IsInf(radius, 0) || position == nil {
		panic("sync: Nearby needs a positive finite radius and a position function")
	}

	// Sessions on a shard all run on its tick loop. Only binding a new
	// instance to a shared definition can cross loops.
	var (
		mu   sync.Mutex
		last *grid[T]
	)

	return func(w *world.World) Interest {
		mu.Lock()
		defer mu.Unlock()

		if last == nil || last.w != w {
			last = &grid[T]{w: w, position: position, radius: radius, heads: make(map[cell]int)}
		}

		return last
	}
}

type cell struct{ x, y int64 }

type point struct {
	x, y   float64
	entity world.Entity
	next   int
}

type grid[T any] struct {
	w        *world.World
	radius   float64
	position func(T) (float64, float64)
	tick     world.TickNum
	ready    bool
	heads    map[cell]int
	points   []point
	visible  EntitySet
}

func (g *grid[T]) invalidate() { g.ready = false }

// Limit cell coordinates to the interval where adjacent integer cells are
// distinguishable. This also rejects infinities and NaNs before conversion.
func (g *grid[T]) locate(row T) (point, cell, bool) {
	x, y := g.position(row)

	cx, cy := math.Floor(x/g.radius), math.Floor(y/g.radius)
	if !(math.Abs(cx) < 1<<52 && math.Abs(cy) < 1<<52) {
		return point{}, cell{}, false
	}

	return point{x: x, y: y}, cell{int64(cx), int64(cy)}, true
}

func (g *grid[T]) rebuild(view world.StateView) {
	g.tick, g.ready = view.Tick(), true
	clear(g.heads)
	g.points = g.points[:0]

	for i := range view.Tables() {
		table := view.Table(i)
		if table.Entry().Type != reflect.TypeFor[T]() {
			continue
		}

		for _, e := range table.Entities() {
			if !g.w.Parent(e).IsZero() {
				continue
			}

			row, _ := world.Get[T](g.w, e)

			p, key, ok := g.locate(row)
			if !ok {
				continue
			}

			p.entity, p.next = e, g.heads[key]
			g.points = append(g.points, p)
			g.heads[key] = len(g.points)
		}

		return
	}
}

func (g *grid[T]) Visible(viewer world.Identity) EntitySet {
	g.visible.Clear()

	view := g.w.View()
	if !g.ready || g.tick != view.Tick() {
		g.rebuild(view)
	}

	for root := range g.w.OwnedBy(viewer) {
		if !g.w.Parent(root).IsZero() {
			continue
		}

		row, found := world.Get[T](g.w, root)
		if !found {
			continue
		}

		center, key, ok := g.locate(row)
		if ok {
			g.query(center, key)
		}

		break
	}

	return g.visible
}

func (g *grid[T]) query(center point, key cell) {
	for x := key.x - 1; x <= key.x+1; x++ {
		for y := key.y - 1; y <= key.y+1; y++ {
			for next := g.heads[cell{x, y}]; next != 0; {
				p := g.points[next-1]

				next = p.next
				if math.Hypot(p.x-center.x, p.y-center.y) <= g.radius {
					g.visible.Add(p.entity)
				}
			}
		}
	}
}
