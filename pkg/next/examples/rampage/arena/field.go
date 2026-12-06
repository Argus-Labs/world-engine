package arena

import (
	"math"

	"github.com/argus-labs/world-engine/pkg/next/cardinal"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/detmath"
	"github.com/argus-labs/world-engine/pkg/next/examples/rampage/combat"
)

const (
	// fieldCell is the side of a grid cell: a few bodies wide, so that a swing's box covers a
	// handful of cells.
	fieldCell = 4.0
	// minHalfExtent and maxHalfExtent bound Config.HalfExtent, and so the grid.
	minHalfExtent = 8
	maxHalfExtent = 512
)

// Field stands in for the physics world: it answers the two queries combat's melee makes, from
// where the tables say the enemies stand and from the arena's walls.
//
// It is a cache, not state. The BroadPhase system fills it from the tables every tick, before
// combat runs, so what it answers during a tick is a function of the state that tick started
// with and of the systems that ran before it. It holds nothing from one tick to the next that a
// tick reads: a shard that was restored or is being replayed fills it again before it is asked.
// For the same reason two shards built from one Modules call, as a test harness builds a shard
// and its twin, can share one Field: each fills it before each of its own ticks.
//
// A Field is used by one goroutine, the one that ticks the shard.
type Field struct {
	half  float64
	cols  int
	walls []Wall

	// staged are the bodies of the tick being filled, in the order they were added, and bodies
	// the same sorted by cell: the bodies of cell c are bodies[starts[c]:starts[c+1]].
	staged []body
	bodies []body
	starts []int32
	next   []int32
	// reach is the largest radius among the bodies: a query's box grows by it.
	reach float64
	// found is the answer to the last OverlapAABB, overwritten by the next.
	found []cardinal.Entity
	// pairs is the BroadPhase system's buffer for the tick's contacts.
	pairs []combat.ContactPair
}

// body is one enemy as the field sees it: a circle.
type body struct {
	entity cardinal.Entity
	x, y   float64
	radius float64
	cell   int32
}

var _ combat.PhysicsQuery = (*Field)(nil)

// NewField returns the empty field of an arena.
func NewField(cfg Config) *Field {
	cols := int(detmath.ToInt64(math.Ceil(2*cfg.HalfExtent/fieldCell))) + 1

	return &Field{
		half:   cfg.HalfExtent,
		cols:   cols,
		walls:  append([]Wall(nil), cfg.Walls...),
		starts: make([]int32, cols*cols+1),
		next:   make([]int32, cols*cols),
	}
}

// column returns the grid column, or row, of a coordinate. A coordinate outside the arena is in
// the nearest edge cell.
func (f *Field) column(v float64) int {
	c := detmath.ToInt64(math.Floor((v + f.half) / fieldCell))

	return int(min(max(c, 0), int64(f.cols-1)))
}

// reset empties the field for a new tick.
func (f *Field) reset() {
	f.staged = f.staged[:0]
	f.reach = 0
}

// add puts one enemy in the field being filled.
func (f *Field) add(e cardinal.Entity, x, y, radius float64) {
	cell := int32(f.column(y)*f.cols + f.column(x)) //nolint:gosec // G115: at most cols*cols, a few thousand

	f.staged = append(f.staged, body{entity: e, x: x, y: y, radius: radius, cell: cell})
	f.reach = math.Max(f.reach, radius)
}

// seal sorts the bodies added since reset by cell, keeping the order they were added in inside a
// cell, after which the field answers queries.
func (f *Field) seal() {
	clear(f.next)

	for i := range f.staged {
		f.next[f.staged[i].cell]++
	}

	at := int32(0)
	for c, n := range f.next {
		f.starts[c] = at
		f.next[c] = at
		at += n
	}

	f.starts[len(f.next)] = at

	if cap(f.bodies) < len(f.staged) {
		f.bodies = make([]body, len(f.staged), cap(f.staged))
	}

	f.bodies = f.bodies[:len(f.staged)]

	for i := range f.staged {
		b := &f.staged[i]
		f.bodies[f.next[b.cell]] = *b
		f.next[b.cell]++
	}
}

// Len returns how many enemies the field holds.
func (f *Field) Len() int {
	return len(f.bodies)
}

// OverlapAABB returns the enemies whose bodies reach into the box, in the field's order: by grid
// cell, and inside a cell in table order. The slice is the field's and is overwritten by the next
// call.
func (f *Field) OverlapAABB(minX, minZ, maxX, maxZ float64) []cardinal.Entity {
	f.found = f.found[:0]

	if !(minX <= maxX && minZ <= maxZ) {
		return f.found
	}

	c0, c1 := f.column(minX-f.reach), f.column(maxX+f.reach)
	r0, r1 := f.column(minZ-f.reach), f.column(maxZ+f.reach)

	for r := r0; r <= r1; r++ {
		row := r * f.cols

		for _, b := range f.bodies[f.starts[row+c0]:f.starts[row+c1+1]] {
			if b.x+b.radius >= minX && b.x-b.radius <= maxX && b.y+b.radius >= minZ && b.y-b.radius <= maxZ {
				f.found = append(f.found, b.entity)
			}
		}
	}

	return f.found
}

// touching appends to dst a contact for every enemy whose body touches a hero standing at (x, y),
// or stands within contactSlack of touching it, in the field's order.
func (f *Field) touching(dst []combat.ContactPair, hero cardinal.Entity, x, y float64) []combat.ContactPair {
	span := heroRadius + f.reach + contactSlack

	c0, c1 := f.column(x-span), f.column(x+span)
	r0, r1 := f.column(y-span), f.column(y+span)

	for r := r0; r <= r1; r++ {
		row := r * f.cols

		for _, b := range f.bodies[f.starts[row+c0]:f.starts[row+c1+1]] {
			dx, dy := b.x-x, b.y-y
			near := heroRadius + b.radius + contactSlack

			if float64(dx*dx)+float64(dy*dy) <= float64(near*near) {
				dst = append(dst, combat.ContactPair{
					EntityA: hero, EntityB: b.entity,
					CategoryA: combat.CollisionCategoryPlayer, CategoryB: combat.CollisionCategoryEnemy,
				})
			}
		}
	}

	return dst
}

// WallBlocksLOS reports whether a wall stands between two points.
func (f *Field) WallBlocksLOS(ax, az, bx, bz float64) bool {
	for i := range f.walls {
		if f.walls[i].crosses(ax, az, bx, bz) {
			return true
		}
	}

	return false
}

// crosses reports whether the segment from a to b touches the wall. It clips the segment against
// the wall's two slabs, with subtractions, divisions and comparisons only: each is exact, so the
// answer is the same on every machine.
func (w Wall) crosses(ax, ay, bx, by float64) bool {
	enter, leave := 0.0, 1.0

	if !clip(ax, bx-ax, w.MinX, w.MaxX, &enter, &leave) {
		return false
	}

	return clip(ay, by-ay, w.MinY, w.MaxY, &enter, &leave)
}

// clip narrows the part of a segment, as the fractions enter and leave of its length, to the part
// inside the slab from lo to hi on one axis, where the segment starts at from and spans delta. It
// reports whether any part is left.
func clip(from, delta, lo, hi float64, enter, leave *float64) bool {
	if delta == 0 {
		return from >= lo && from <= hi
	}

	near, far := (lo-from)/delta, (hi-from)/delta
	if near > far {
		near, far = far, near
	}

	*enter, *leave = math.Max(*enter, near), math.Min(*leave, far)

	return *enter <= *leave
}
