package arena

import (
	"math/rand/v2"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/pkg/next/cardinal"
	"github.com/argus-labs/world-engine/pkg/next/examples/rampage/combat"
)

// fill puts bodies in a field as the BroadPhase system does.
func fill(f *Field, bodies []body) {
	f.reset()

	for _, b := range bodies {
		f.add(b.entity, b.x, b.y, b.radius)
	}

	f.seal()
}

// scatter returns n bodies in and a little around an arena, some of them on top of each other.
func scatter(r *rand.Rand, cfg Config, n int) []body {
	bodies := make([]body, 0, n)
	span := cfg.HalfExtent + 3

	for i := range n {
		b := body{
			entity: cardinal.Entity(i + 1),
			x:      (r.Float64()*2 - 1) * span,
			y:      (r.Float64()*2 - 1) * span,
			radius: 0.3 + r.Float64()*2,
		}

		if i > 0 && r.IntN(10) == 0 {
			b.x, b.y = bodies[i-1].x, bodies[i-1].y
		}

		bodies = append(bodies, b)
	}

	return bodies
}

// TestFieldOverlapIsTheBruteForceAnswer: the grid finds exactly the bodies a walk over all of
// them finds, whatever the box, and names each once.
func TestFieldOverlapIsTheBruteForceAnswer(t *testing.T) {
	t.Parallel()

	for _, cfg := range []Config{TierS(), TierR(), {HalfExtent: minHalfExtent}} {
		r := rand.New(rand.NewPCG(1, uint64(cfg.HalfExtent)))
		f := NewField(cfg)

		for round := range 20 {
			bodies := scatter(r, cfg, round*25)
			fill(f, bodies)
			require.Equal(t, len(bodies), f.Len())

			for range 200 {
				x, y := (r.Float64()*2-1)*(cfg.HalfExtent+6), (r.Float64()*2-1)*(cfg.HalfExtent+6)
				w, h := r.Float64()*12, r.Float64()*12

				if r.IntN(8) == 0 {
					w, h = 0, 0
				}

				want := map[cardinal.Entity]bool{}

				for _, b := range bodies {
					if b.x+b.radius >= x && b.x-b.radius <= x+w && b.y+b.radius >= y && b.y-b.radius <= y+h {
						want[b.entity] = true
					}
				}

				got := map[cardinal.Entity]bool{}

				for _, e := range f.OverlapAABB(x, y, x+w, y+h) {
					require.False(t, got[e], "entity %d is named twice", e)
					got[e] = true
				}

				require.Equal(t, want, got, "box at (%v, %v), %v by %v", x, y, w, h)
			}
		}
	}
}

// TestFieldOrder: what the field answers is in an order that depends on where the bodies stand and
// on the order they were added in, which is table order, and on nothing else. A field that has
// been used answers as a new one does.
func TestFieldOrder(t *testing.T) {
	t.Parallel()

	cfg := TierS()
	r := rand.New(rand.NewPCG(5, 6))

	used := NewField(cfg)
	for range 5 {
		fill(used, scatter(r, cfg, 300))
	}

	bodies := scatter(r, cfg, 250)
	fresh := NewField(cfg)

	fill(used, bodies)
	fill(fresh, bodies)

	whole := cfg.HalfExtent + 10
	all := append([]cardinal.Entity(nil), fresh.OverlapAABB(-whole, -whole, whole, whole)...)

	require.Len(t, all, len(bodies))
	assert.Equal(t, all, used.OverlapAABB(-whole, -whole, whole, whole))

	// Two bodies in one cell come in the order they were added.
	pair := []body{{entity: 9, x: 1, y: 1, radius: 0.5}, {entity: 3, x: 1.5, y: 1.5, radius: 0.5}}

	fill(fresh, pair)
	assert.Equal(t, []cardinal.Entity{9, 3}, fresh.OverlapAABB(0, 0, 2, 2))

	// An empty box, and a box that is inside out, hold nothing.
	assert.Empty(t, fresh.OverlapAABB(2, 2, 0, 0))

	fill(fresh, nil)
	assert.Empty(t, fresh.OverlapAABB(-whole, -whole, whole, whole))
}

// TestFieldTouching: the contacts of a hero are the bodies within reach of it, each once.
func TestFieldTouching(t *testing.T) {
	t.Parallel()

	cfg := TierS()
	r := rand.New(rand.NewPCG(8, 9))
	f := NewField(cfg)

	const hero = cardinal.Entity(7777)

	for round := range 30 {
		bodies := scatter(r, cfg, 400)
		fill(f, bodies)

		x, y := (r.Float64()*2-1)*cfg.HalfExtent, (r.Float64()*2-1)*cfg.HalfExtent
		want := map[cardinal.Entity]bool{}

		for _, b := range bodies {
			dx, dy := b.x-x, b.y-y
			near := heroRadius + b.radius + contactSlack

			if float64(dx*dx)+float64(dy*dy) <= float64(near*near) {
				want[b.entity] = true
			}
		}

		got := map[cardinal.Entity]bool{}

		for _, pair := range f.touching(nil, hero, x, y) {
			require.Equal(t, hero, pair.EntityA)
			require.Equal(t, combat.CollisionCategoryPlayer, pair.CategoryA)
			require.Equal(t, combat.CollisionCategoryEnemy, pair.CategoryB)
			require.False(t, got[pair.EntityB], "round %d: entity %d is named twice", round, pair.EntityB)

			got[pair.EntityB] = true
		}

		require.Equal(t, want, got, "round %d", round)
	}
}

func TestWallBlocksLineOfSight(t *testing.T) {
	t.Parallel()

	cfg := TierS()
	cfg.Walls = []Wall{{MinX: -1, MinY: 7, MaxX: 1, MaxY: 9}, {MinX: 10, MinY: -3, MaxX: 11, MaxY: 3}}
	f := NewField(cfg)

	for name, c := range map[string]struct {
		ax, ay, bx, by float64
		blocked        bool
	}{
		"straight through":          {0, 0, 0, 20, true},
		"through, the other way":    {0, 20, 0, 0, true},
		"diagonally through":        {-5, 5, 5, 11, true},
		"past the corner":           {-5, 5, -1.5, 11, false},
		"stops short":               {0, 0, 0, 6.5, false},
		"ends inside":               {0, 0, 0, 8, true},
		"starts inside":             {0, 8, 30, 30, true},
		"wholly inside":             {-0.5, 7.5, 0.5, 8.5, true},
		"along the side, outside":   {1.5, 0, 1.5, 20, false},
		"along the side, on it":     {1, 0, 1, 20, true},
		"ends on the face":          {0, 0, 0, 7, true},
		"a point outside":           {3, 3, 3, 3, false},
		"a point inside":            {0, 8, 0, 8, true},
		"level, below the wall":     {-9, 6, 9, 6, false},
		"level, through the wall":   {-9, 8, 9, 8, true},
		"through the second wall":   {5, 0, 15, 1, true},
		"between the two walls":     {5, 0, 9, 6, false},
		"away from both":            {-20, -20, -10, -25, false},
		"toward the wall, too far":  {0, -20, 0, -10, false},
		"beyond the wall, pointing": {0, 10, 0, 20, false},
	} {
		assert.Equal(t, c.blocked, f.WallBlocksLOS(c.ax, c.ay, c.bx, c.by), name)
		assert.Equal(t, c.blocked, f.WallBlocksLOS(c.bx, c.by, c.ax, c.ay), name+", seen from the other end")
	}

	// An arena with no wall blocks nothing.
	cfg.Walls = nil
	assert.False(t, NewField(cfg).WallBlocksLOS(0, 0, 0, 20))
}

// TestFieldKeepsItsWalls: the field copies the walls it was built with.
func TestFieldKeepsItsWalls(t *testing.T) {
	t.Parallel()

	cfg := TierS()
	f := NewField(cfg)

	cfg.Walls[0] = Wall{MinX: 20, MinY: 20, MaxX: 21, MaxY: 21}

	assert.True(t, f.WallBlocksLOS(0, 0, 0, 20))
}
