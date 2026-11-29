package physics2d_test

// Multi-instance isolation: each Plugin instance owns its own pure-Go Box2D world, so two
// Cardinal worlds in one process simulate fully independently.

import (
	"testing"

	"github.com/argus-labs/world-engine/pkg/cardinal"
	physics "github.com/argus-labs/world-engine/pkg/plugin/physics2d"
	"github.com/stretchr/testify/require"
)

func spawnBallAndFloor(w *cardinal.World, x float64, ballID *cardinal.EntityID) {
	w.RegisterSystem(funcSystem(func(w *cardinal.World) {
		floor := w.Create[spawnArchetype]()
		floor.Set(harnessTag{Role: "floor"})
		floor.Set(physics.Transform2D{Position: physics.Vec2{X: x, Y: 0}})
		floor.Set(physics.Velocity2D{})
		floor.Set(newRigid(physics.BodyTypeStatic, boxColliderShapes(10, 0.5)...))

		ball := w.Create[spawnArchetype]()
		ball.Set(harnessTag{Role: "ball"})
		ball.Set(physics.Transform2D{Position: physics.Vec2{X: x, Y: 5}})
		ball.Set(physics.Velocity2D{})
		ball.Set(newRigid(physics.BodyTypeDynamic, circleColliderShapes()...))

		*ballID = ball.ID()
	}), cardinal.WithPhase(cardinal.Init))
}

// TestMultiInstance_IndependentWorlds proves two plugins in one process simulate independently:
// different gravity per world, interleaved ticking, no cross-talk in body state, engines, or
// queries.
func TestMultiInstance_IndependentWorlds(t *testing.T) {
	t.Parallel()

	var ballA, ballB cardinal.EntityID

	wA, pA := makeWorld(t, physics.Vec2{X: 0, Y: -10}, func(w *cardinal.World, _ *physics.Plugin) {
		spawnBallAndFloor(w, 0, &ballA)
	})
	wB, pB := makeWorld(t, physics.Vec2{}, func(w *cardinal.World, _ *physics.Plugin) {
		spawnBallAndFloor(w, 100, &ballB)
	})

	// Interleave ticks so any accidental shared backend state would corrupt one of the two.
	for range 60 {
		wA.Tick()
		wB.Tick()
	}

	require.NotNil(t, pA.Engine(), "world A engine must exist")
	require.NotNil(t, pB.Engine(), "world B engine must exist")
	require.NotSame(t, pA.Engine(), pB.Engine(), "each plugin must own a distinct Box2D world")

	yA := wA.Entity(ballA).Get[physics.Transform2D]().Position.Y
	yB := wB.Entity(ballB).Get[physics.Transform2D]().Position.Y

	require.Less(t, yA, 4.0, "world A ball must fall under gravity")
	require.InDelta(t, 5.0, yB, 1e-9, "world B ball must not move in zero gravity")

	// Queries are scoped to their own world: world A's ball is at x~0, world B's at x=100.
	rayA := pA.Raycast(physics.RaycastRequest{
		Origin: physics.Vec2{X: 100, Y: 5}, End: physics.Vec2{X: 100, Y: 4},
	})
	require.False(t, rayA.Hit, "world A must not see world B's ball")

	rayB := pB.Raycast(physics.RaycastRequest{
		Origin: physics.Vec2{X: 100, Y: 6.5}, End: physics.Vec2{X: 100, Y: 3},
	})
	require.True(t, rayB.Hit, "world B must see its own ball")
	require.Equal(t, ballB, rayB.Entity, "world B raycast hits its own ball entity")

	// Resetting one plugin must not touch the other.
	pA.Reset()
	require.Nil(t, pA.Engine(), "world A engine gone after Reset")
	require.NotNil(t, pB.Engine(), "world B engine unaffected by world A Reset")

	tickN(t, wB, 30)
	require.InDelta(t, 5.0, wB.Entity(ballB).Get[physics.Transform2D]().Position.Y, 1e-9,
		"world B still simulates cleanly after world A Reset")

	// World A rebuilds from ECS on its next tick.
	tickN(t, wA, 1)
	require.NotNil(t, pA.Engine(), "world A engine rebuilt after Reset + tick")
}
