package sync

import (
	"math"
	"reflect"
	"sync"
	"weak"

	"github.com/argus-labs/world-engine/world"
)

// Nearby makes a server.Options.Interest factory for a circular area around
// the viewer's first owned root with a position, in spawn order. Only roots
// with a position qualify. Children follow their root. A spectator without a
// center sees no public entities. Vars and owner rows keep their routes.
//
// Supply a pure function of the table row in game units. The radius must be
// positive and finite. A grid is built at most once per tick for all viewers
// of the same shard. The factory may be reused across shard instances.
func Nearby[T any](radius float64, position func(T) (x, y float64)) func(*world.World) Interest {
	if radius <= 0 || math.IsNaN(radius) || math.IsInf(radius, 0) || position == nil {
		panic("sync: Nearby needs a positive finite radius and a position function")
	}

	// A definition can outlive its shards. Keep an index only while viewers
	// use it. Binding an instance can cross tick loops, querying it cannot.
	var mu sync.Mutex

	grids := make(map[weak.Pointer[world.World]]weak.Pointer[grid[T]])

	return func(w *world.World) Interest {
		mu.Lock()
		defer mu.Unlock()

		key := weak.Make(w)
		if cached := grids[key].Value(); cached != nil {
			return cached
		}

		for k, ref := range grids {
			if ref.Value() == nil {
				delete(grids, k)
			}
		}

		fresh := &grid[T]{
			w:        w,
			position: position,
			radius:   radius,
			heads:    make(map[cell]int),
			centers:  make(map[world.Identity]centerEntry),
		}
		grids[key] = weak.Make(fresh)

		return fresh
	}
}

type cell struct{ x, y int64 }

type point struct {
	x, y   float64
	entity world.Entity
	next   int
}

type centerEntry struct {
	seq     uint64
	pt      point
	key     cell
	located bool
}

type grid[T any] struct {
	w           *world.World
	radius      float64
	position    func(T) (float64, float64)
	tableIdx    int
	tableSet    bool
	tick        world.TickNum
	spawnSeq    uint64
	tableLen    int
	resyncEpoch uint64
	ready       bool
	heads       map[cell]int
	centers     map[world.Identity]centerEntry
	points      []point
	visible     EntitySet
}

func (g *grid[T]) onResync(epoch uint64) {
	if g.resyncEpoch != epoch {
		g.resyncEpoch = epoch
		g.ready = false
	}
}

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

func (g *grid[T]) resolveTable(view world.StateView) (world.TableView, bool) {
	if !g.tableSet {
		g.tableIdx = -1
		g.tableSet = true

		for i := range view.Tables() {
			if view.Table(i).Entry().Type == reflect.TypeFor[T]() {
				g.tableIdx = i

				break
			}
		}
	}

	if g.tableIdx < 0 {
		return world.TableView{}, false
	}

	return view.Table(g.tableIdx), true
}

func (g *grid[T]) rebuild(view world.StateView, table world.TableView, hasTable bool) {
	g.tick = view.Tick()
	g.spawnSeq = view.SpawnSeq()
	g.ready = true

	clear(g.heads)
	clear(g.centers)
	g.points = g.points[:0]

	if !hasTable {
		g.tableLen = 0
		return
	}

	g.tableLen = table.Len()

	for j := range table.Len() {
		e, ptr := table.Row(j)

		slot := view.EntitySlot(int(e.Index()))
		if !slot.Parent.IsZero() {
			continue
		}

		p, key, located := g.locate(*(*T)(ptr))
		if located {
			p.entity, p.next = e, g.heads[key]
			g.points = append(g.points, p)
			g.heads[key] = len(g.points)
		}

		if slot.Owner != "" {
			if prev, ok := g.centers[slot.Owner]; !ok || slot.Seq < prev.seq {
				g.centers[slot.Owner] = centerEntry{seq: slot.Seq, pt: p, key: key, located: located}
			}
		}
	}
}

func (g *grid[T]) Visible(viewer world.Identity) EntitySet {
	g.visible.Clear()

	view := g.w.View()
	table, ok := g.resolveTable(view)

	tableLen := 0
	if ok {
		tableLen = table.Len()
	}

	if !g.ready || g.tick != view.Tick() || g.spawnSeq != view.SpawnSeq() || g.tableLen != tableLen {
		g.rebuild(view, table, ok)
	}

	if !ok {
		return g.visible
	}

	if center, found := g.centers[viewer]; found && center.located {
		g.query(center.pt, center.key)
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
