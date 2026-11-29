package physics2d_test

import (
	"testing"

	"github.com/argus-labs/world-engine/pkg/cardinal"
	physics "github.com/argus-labs/world-engine/pkg/plugin/physics2d"
	"github.com/stretchr/testify/require"
)

// TestReconcileErrorDoesNotSkipLaterEntities_Pipeline drives the real PreUpdate physics pipeline
// (reconcile -> step -> writeback) through cardinal.NewTestWorld. When entity A (lower EntityID)
// fails reconcile validation, entity B (higher EntityID) must still reconcile and write back,
// A's pending teleport must survive (writeback skipped A), and repairing A resumes writeback.
func TestReconcileErrorDoesNotSkipLaterEntities_Pipeline(t *testing.T) {
	t.Parallel()

	boxShape := physics.ColliderShape{
		ShapeType:    physics.ShapeTypeBox,
		HalfExtents:  physics.Vec2{X: 0.5, Y: 0.5},
		Density:      1,
		CategoryBits: 0xFFFF,
		MaskBits:     0xFFFF,
	}

	var idA, idB cardinal.EntityID

	w, _ := makeWorld(t, physics.Vec2{X: 0, Y: -10}, func(w *cardinal.World, _ *physics.Plugin) {
		w.RegisterSystem(funcSystem(func(w *cardinal.World) {
			spawn := func(x float64) cardinal.EntityID {
				row := w.Create[spawnArchetype]()
				row.Set(harnessTag{Role: "box"})
				row.Set(physics.Transform2D{Position: physics.Vec2{X: x, Y: 50}})
				row.Set(physics.Velocity2D{})
				row.Set(newRigid(physics.BodyTypeDynamic, boxShape))

				return row.ID()
			}
			idA = spawn(0)
			idB = spawn(100)
		}), cardinal.WithPhase(cardinal.Init))
	})

	require.Less(t, idA, idB, "entity A must sort before entity B")

	// Settle a couple ticks so both bodies exist and simulate normally.
	tickN(t, w, 3)

	// Break A (empty shapes) with a pending teleport, and teleport B.
	w.Entity(idA).Set(physics.Transform2D{Position: physics.Vec2{X: 50, Y: 7}})
	w.Entity(idA).Set(newRigid(physics.BodyTypeDynamic))
	w.Entity(idB).Set(physics.Transform2D{Position: physics.Vec2{X: 200, Y: 200}})

	w.Tick()

	trA := w.Entity(idA).Get[physics.Transform2D]()
	require.InDelta(t, 50, trA.Position.X, epsilon, "A ECS X frozen at pending teleport: %v", trA)
	require.InDelta(t, 7, trA.Position.Y, epsilon, "A ECS Y frozen at pending teleport (writeback skipped A): %v", trA)

	trB := w.Entity(idB).Get[physics.Transform2D]()
	require.InDelta(t, 200, trB.Position.X, epsilon, "B ECS X teleported (loop continued past A failure): %v", trB)
	require.Less(t, trB.Position.Y, 200.0, "B ECS Y fell from teleport (writeback ran for B): %v", trB)

	// Repair A: valid collider again, keep the pending teleport.
	w.Entity(idA).Set(newRigid(physics.BodyTypeDynamic, boxShape))

	w.Tick()

	trA = w.Entity(idA).Get[physics.Transform2D]()
	require.InDelta(t, 50, trA.Position.X, epsilon, "A ECS X at teleport X after repair: %v", trA)
	require.Less(t, trA.Position.Y, 7.0, "A ECS Y fell after repair (writeback resumed for A): %v", trA)
}
