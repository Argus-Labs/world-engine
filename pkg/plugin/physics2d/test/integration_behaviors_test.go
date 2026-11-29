package physics2d_test

import (
	"testing"

	"github.com/argus-labs/world-engine/pkg/cardinal"
	physics "github.com/argus-labs/world-engine/pkg/plugin/physics2d"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestCompoundPerShapeSensorFilterInOverlapAABB verifies that OverlapAABB applies IncludeSensors
// per shape on a compound body: a solid shape is returned when IncludeSensors=false, while the
// sensor sub-shape is included only when IncludeSensors=true.
func TestCompoundPerShapeSensorFilterInOverlapAABB(t *testing.T) {
	t.Parallel()

	var compoundID cardinal.EntityID

	w, p := makeWorld(t, physics.Vec2{}, func(w *cardinal.World, _ *physics.Plugin) {
		w.RegisterSystem(funcSystem(func(w *cardinal.World) {
			solid := physics.ColliderShape{
				ShapeType:    physics.ShapeTypeBox,
				HalfExtents:  physics.Vec2{X: 0.5, Y: 0.5},
				LocalOffset:  physics.Vec2{X: -1, Y: 0},
				Density:      1,
				CategoryBits: 1,
				MaskBits:     ^uint64(0),
			}
			sensor := physics.ColliderShape{
				ShapeType:    physics.ShapeTypeBox,
				HalfExtents:  physics.Vec2{X: 0.5, Y: 0.5},
				LocalOffset:  physics.Vec2{X: 1, Y: 0},
				IsSensor:     true,
				CategoryBits: 1,
				MaskBits:     ^uint64(0),
			}

			e := w.Create[spawnArchetype]()
			e.Set(harnessTag{Role: "compound"})
			e.Set(physics.Transform2D{})
			e.Set(physics.Velocity2D{})
			e.Set(newRigidNoGravity(physics.BodyTypeStatic, solid, sensor))
			compoundID = e.ID()
		}), cardinal.WithPhase(cardinal.Init))
	})

	w.Tick()

	withoutSensors := p.OverlapAABB(physics.AABBOverlapRequest{
		Min: physics.Vec2{X: -2, Y: -1},
		Max: physics.Vec2{X: 2, Y: 1},
		Filter: &physics.Filter{
			CategoryBits:   ^uint64(0),
			MaskBits:       ^uint64(0),
			IncludeSensors: false,
		},
	})
	require.Equal(t, []physics.AABBOverlapHit{{Entity: compoundID, ShapeIndex: 0}}, withoutSensors.Hits)

	withSensors := p.OverlapAABB(physics.AABBOverlapRequest{
		Min: physics.Vec2{X: -2, Y: -1},
		Max: physics.Vec2{X: 2, Y: 1},
		Filter: &physics.Filter{
			CategoryBits:   ^uint64(0),
			MaskBits:       ^uint64(0),
			IncludeSensors: true,
		},
	})
	assert.ElementsMatch(t, []physics.AABBOverlapHit{
		{Entity: compoundID, ShapeIndex: 0},
		{Entity: compoundID, ShapeIndex: 1},
	}, withSensors.Hits)
}

// TestStaticBodyTransformEditReflectedByRaycast verifies that moving a static body's Transform2D
// updates its Box2D shape position so subsequent raycasts miss the old location and hit the new one.
func TestStaticBodyTransformEditReflectedByRaycast(t *testing.T) {
	t.Parallel()

	var (
		wall  cardinal.Entity
		moved bool
	)

	w, p := makeWorld(t, physics.Vec2{}, func(w *cardinal.World, _ *physics.Plugin) {
		w.RegisterSystem(funcSystem(func(w *cardinal.World) {
			wall = w.Create[spawnArchetype]()
			wall.Set(harnessTag{Role: "wall"})
			wall.Set(physics.Transform2D{Position: physics.Vec2{X: 5, Y: 0}})
			wall.Set(physics.Velocity2D{})
			wall.Set(newRigid(physics.BodyTypeStatic, boxColliderShapes(0.5, 2)...))
		}), cardinal.WithPhase(cardinal.Init))

		w.RegisterSystem(funcSystem(func(*cardinal.World) {
			if moved {
				wall.Set(physics.Transform2D{Position: physics.Vec2{X: 5, Y: 10}})
			}
		}), cardinal.WithPhase(cardinal.Update))
	})

	w.Tick()

	hitAtOld := p.Raycast(physics.RaycastRequest{
		Origin: physics.Vec2{X: 0, Y: 0},
		End:    physics.Vec2{X: 10, Y: 0},
	})
	require.True(t, hitAtOld.Hit)
	assert.Equal(t, wall.ID(), hitAtOld.Entity)

	moved = true

	w.Tick() // Update mutates Transform2D.
	w.Tick() // Next PreUpdate reconciles Transform2D into Box2D.

	missAtOld := p.Raycast(physics.RaycastRequest{
		Origin: physics.Vec2{X: 0, Y: 0},
		End:    physics.Vec2{X: 10, Y: 0},
	})
	assert.False(t, missAtOld.Hit, "raycast at old position must miss after moving static body")

	hitAtNew := p.Raycast(physics.RaycastRequest{
		Origin: physics.Vec2{X: 0, Y: 10},
		End:    physics.Vec2{X: 10, Y: 10},
	})
	require.True(t, hitAtNew.Hit, "raycast at new position must hit moved static body")
	assert.Equal(t, wall.ID(), hitAtNew.Entity)
}

// TestMutateComponentsAndResetInsideSystem verifies that an Update system can both mutate physics
// components and call Plugin.Reset(), with the next PreUpdate tick cleanly rebuilding from ECS.
func TestMutateComponentsAndResetInsideSystem(t *testing.T) {
	t.Parallel()

	var (
		ball        cardinal.Entity
		triggerEdit bool
	)

	w, p := makeWorld(t, physics.Vec2{X: 0, Y: -9.8}, func(w *cardinal.World, p *physics.Plugin) {
		w.RegisterSystem(funcSystem(func(w *cardinal.World) {
			ball = w.Create[spawnArchetype]()
			ball.Set(harnessTag{Role: "ball"})
			ball.Set(physics.Transform2D{Position: physics.Vec2{X: 0, Y: 10}})
			ball.Set(physics.Velocity2D{})
			ball.Set(newRigid(physics.BodyTypeDynamic, circleColliderShapes()...))
		}), cardinal.WithPhase(cardinal.Init))

		w.RegisterSystem(funcSystem(func(*cardinal.World) {
			if triggerEdit {
				triggerEdit = false

				ball.Set(physics.Transform2D{Position: physics.Vec2{X: 3, Y: 20}})
				ball.Set(physics.Velocity2D{})
				p.Reset()
			}
		}), cardinal.WithPhase(cardinal.Update))
	})

	tickN(t, w, 5)

	triggerEdit = true

	w.Tick() // Update teleports ball and resets the plugin.
	assert.Nil(t, p.Engine(), "Reset inside Update drops derived Box2D world")

	w.Tick() // Next PreUpdate rebuilds from ECS without stepping.
	require.NotNil(t, p.Engine(), "PreUpdate must rebuild Box2D world after Reset")

	bodyID, ok := p.BodyID(ball.ID())
	require.True(t, ok)

	pos := p.Engine().BodyPosition(bodyID)
	assert.InDelta(t, 3.0, pos.X, epsilon)
	assert.InDelta(t, 20.0, pos.Y, epsilon)

	// Subsequent ticks resume stepping normally under gravity.
	w.Tick()
	assert.Less(t, p.Engine().BodyPosition(bodyID).Y, 20.0)
}
