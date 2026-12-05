package physics2d_test

// Multi-instance isolation: every shard owns its own pure-Go Box2D world, so several shards in
// one process simulate fully independently.

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/pkg/box2d"
	"github.com/argus-labs/world-engine/pkg/next/cardinal"
	physics "github.com/argus-labs/world-engine/pkg/next/cardinal/physics2d"
)

// multiSpawnBallAndFloor spawns a floor at (x, 0) and a ball above it, and returns the ball.
func multiSpawnBallAndFloor(h *worldHelper, x float64) cardinal.Entity {
	h.t.Helper()

	h.spawn("floor", x, 0, body(physics.BodyTypeStatic, withFilter(box(10, 0.5), 0xFFFF, 0xFFFF, 0)))

	return h.spawn("ball", x, 5, body(physics.BodyTypeDynamic, withFilter(circle(0.5), 0xFFFF, 0xFFFF, 0)))
}

// TestMultiInstance_IndependentWorlds proves two physics worlds in one process simulate
// independently: different gravity per world, interleaved ticking, no cross-talk in body state,
// Box2D worlds or queries, and an invalidation of one that leaves the other alone.
func TestMultiInstance_IndependentWorlds(t *testing.T) {
	t.Parallel()

	hA := newWorld(t)
	ballA := multiSpawnBallAndFloor(hA, 0)

	hB := newWorld(t, withZeroGravity())
	ballB := multiSpawnBallAndFloor(hB, 100)

	// World A again, ticked on its own: what A must compute if B leaves it alone.
	hSolo := newWorld(t)
	multiSpawnBallAndFloor(hSolo, 0)

	// Interleave ticks so any accidental shared backend state would corrupt one of the two.
	for range 60 {
		hA.tick()
		hB.tick()
	}

	hSolo.tickN(60)
	require.Equal(t, hSolo.w.Digest(), hA.w.Digest(), "world A computes the same with or without world B beside it")

	// Each harness world is two shards built from one ModuleDef: four Box2D worlds in all.
	worlds := append(miscPerShard(hA, physics.WorldOf), miscPerShard(hB, physics.WorldOf)...)

	seen := make(map[*box2d.World]bool, len(worlds))
	for i, w := range worlds {
		require.NotNil(t, w, "shard %d must have a Box2D world", i)
		require.False(t, seen[w], "shard %d shares its Box2D world with another shard", i)

		seen[w] = true
	}

	require.Less(t, hA.pos(ballA).Y, 4.0, "world A's ball must fall under gravity")
	require.InDelta(t, 5.0, hB.pos(ballB).Y, 1e-9, "world B's ball must not move in zero gravity")

	// Queries are scoped to their own world: world A's ball is at x~0, world B's at x=100.
	rayA := hA.raycast(100, 5, 100, 4, nil)
	require.False(t, rayA.Hit, "world A must not see world B's ball")

	rayB := hB.raycast(100, 6.5, 100, 3, nil)
	require.True(t, rayB.Hit, "world B must see its own ball")
	require.Equal(t, ballB, rayB.Entity, "world B's ray hits its own ball")

	// Invalidating one world must not touch the other.
	hA.invalidate()
	require.False(t, miscWorldBuilt(hA), "world A's Box2D world is gone after its invalidation")
	require.True(t, miscWorldBuilt(hB), "world B's Box2D world is unaffected by world A's invalidation")

	hB.tickN(30)
	require.InDelta(t, 5.0, hB.pos(ballB).Y, 1e-9, "world B still simulates cleanly after world A's invalidation")

	// World A rebuilds from its tables on its next tick.
	hA.tick()
	assert.True(t, miscWorldBuilt(hA), "world A's Box2D world is rebuilt by its next tick")
	assert.True(t, miscEngineBodyOf(hA, ballA).Exists, "world A's ball is back in the rebuilt world")
}
