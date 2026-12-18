package sync_test

import (
	"math"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/world"
	"github.com/argus-labs/world-engine/world/sync"
)

func TestNearbyRoutesWholeRootsAcrossNegativeCellBoundaries(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	nearby := sync.Nearby(5, func(row Pub) (float64, float64) {
		return float64(row.N), 0
	})
	filter := nearby(w.shard)
	assert.Same(t, filter, nearby(w.shard))
	a, err := w.builder.Connect(alice, filter)
	require.NoError(t, err)
	b, err := w.builder.Connect(bob, nearby(w.shard))
	require.NoError(t, err)
	w.baseline(&client{id: a, mirror: sync.NewMirror(w.catalog)})
	w.baseline(&client{id: b, mirror: sync.NewMirror(w.catalog)})

	step := func(x int64) []sync.Frame {
		return w.step(w.do(alice, Op{Kind: opSetPub, Entity: freeRoot, N: x}))
	}

	frames := step(-5)
	assert.ElementsMatch(t, []world.Entity{freeRoot, freeChild}, deleted[Pub](w, frameFor(t, w, frames, a)))
	assert.Empty(t, deleted[Pub](w, frameFor(t, w, frames, b)))

	frames = step(-4)
	assert.Len(t, upserted[Pub](w, frameFor(t, w, frames, a)), 2)
	assert.Empty(t, upserted[Pub](w, frameFor(t, w, frames, b)))
	assert.Empty(t, upserted[Own](w, frameFor(t, w, frames, b)))
	frames = step(7)
	assert.Len(t, deleted[Pub](w, frameFor(t, w, frames, a)), 2)
}

func TestNearbyUsesACircleAndReindexesAfterSameTickRestore(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	filter := sync.Nearby(5, func(row Pub) (float64, float64) {
		if row.N == 1 {
			return 0, 0
		}

		return 3, float64(row.N)
	})(w.shard)
	_, err := w.builder.Connect(alice, filter)
	require.NoError(t, err)

	for _, distance := range []int64{4, 5, 4} {
		require.NoError(t, w.shard.Do(func(*world.Context) {
			w.game.Pub.Set(freeRoot, Pub{N: distance})
		}))
		w.builder.Resync()

		set := filter.Visible(alice)
		assert.Equal(t, distance == 4, set.Has(freeRoot))
		assert.True(t, set.Has(aliceRoot))
		assert.False(t, set.Has(freeChild))
	}

	assert.Panics(t, func() { sync.Nearby(math.NaN(), func(Pub) (float64, float64) { return 0, 0 }) })
}

func TestNearbyDropsNonFinitePositions(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	filter := sync.Nearby(1, func(Pub) (float64, float64) { return math.NaN(), 0 })(w.shard)
	set := filter.Visible(alice)
	assert.False(t, set.Has(aliceRoot))
}

func TestNearbyRebuildsWhenAllViewersLeftBeforeARestore(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	filter := sync.Nearby(5, func(row Pub) (float64, float64) { return float64(row.N), 0 })(w.shard)
	require.NoError(t, w.shard.Do(func(*world.Context) {
		w.game.Pub.Set(freeRoot, Pub{N: 2})
	}))
	w.builder.Resync()
	id, err := w.builder.Connect(alice, filter)
	require.NoError(t, err)

	before := filter.Visible(alice)
	require.True(t, before.Has(freeRoot))
	require.NoError(t, w.builder.Disconnect(id))
	require.NoError(t, w.shard.Do(func(*world.Context) {
		w.game.Pub.Set(freeRoot, Pub{N: 15})
	}))
	w.builder.Resync()
	_, err = w.builder.Connect(alice, filter)
	require.NoError(t, err)

	after := filter.Visible(alice)
	require.False(t, after.Has(freeRoot))
}

func TestNearbySharesOneIndexPerActiveShard(t *testing.T) {
	t.Parallel()
	one, two := newWorld(t), newWorld(t)
	near := sync.Nearby(5, func(row Pub) (float64, float64) { return float64(row.N), 0 })
	a, b := near(one.shard), near(two.shard)
	assert.NotSame(t, a, b)
	assert.Same(t, a, near(one.shard))
	assert.Same(t, b, near(two.shard))
}
