package internal

import (
	"fmt"
	"math"
	"slices"
	"testing"

	"github.com/argus-labs/world-engine/pkg/box2d"
	"github.com/argus-labs/world-engine/pkg/cardinal"
	"github.com/argus-labs/world-engine/pkg/immutable"
	"github.com/argus-labs/world-engine/pkg/plugin/physics2d/component"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// boxShape is a valid unit box collider shared across the reconcile-error tests.
var boxShape = component.ColliderShape{
	ShapeType:    component.ShapeTypeBox,
	HalfExtents:  component.Vec2{X: 0.5, Y: 0.5},
	Density:      1,
	CategoryBits: 1,
	MaskBits:     ^uint64(0),
}

// boxBody returns a dynamic body with the shared box shape and Box2D-compatible defaults
// (Active/Awake/SleepingAllowed true, GravityScale 1), via component.NewPhysicsBody2D.
func boxBody() component.PhysicsBody2D {
	return component.NewPhysicsBody2D(component.BodyTypeDynamic, boxShape)
}

// physicsArchetype is the component set for a physics entity: Transform2D, Velocity2D, PhysicsBody2D.
type physicsArchetype struct {
	Transform   component.Transform2D
	Velocity    component.Velocity2D
	PhysicsBody component.PhysicsBody2D
}

// runOnceSystem runs a single closure as a Cardinal system on the world's system goroutine.
type runOnceSystem struct {
	run func(*cardinal.World)
}

func (s *runOnceSystem) Run(w *cardinal.World) { s.run(w) }

// entriesFromECS reads the authoritative physics components off each entity in handle order.
func entriesFromECS(entities ...cardinal.Entity) []physicsEntry {
	out := make([]physicsEntry, 0, len(entities))
	for _, e := range entities {
		out = append(out, physicsEntry{
			entityID:    e.ID(),
			transform:   e.Get[component.Transform2D](),
			velocity:    e.Get[component.Velocity2D](),
			physicsBody: e.Get[component.PhysicsBody2D](),
		})
	}

	return out
}

// requireXY compares a coordinate pair against the expected values within epsilon, labeling
// the assertion with a phase so a failure names which pipeline stage it came from.
func requireXY(t *testing.T, phase string, x, y, wantX, wantY float64) {
	t.Helper()
	require.InDelta(t, wantX, x, 1e-6, "%s: X = %.6f, want %.6f", phase, x, wantX)
	require.InDelta(t, wantY, y, 1e-6, "%s: Y = %.6f, want %.6f", phase, y, wantY)
}

// registerPhysicsWorld registers the three physics components on a test world.
func registerPhysicsWorld(w *cardinal.World) {
	w.RegisterComponent[component.Transform2D]()
	w.RegisterComponent[component.Velocity2D]()
	w.RegisterComponent[component.PhysicsBody2D]()
}

// spawnBoxAt creates a dynamic box entity at pos and returns it.
func spawnBoxAt(w *cardinal.World, pos component.Vec2) cardinal.Entity {
	e := w.Create[physicsArchetype]()
	e.Set(component.Transform2D{Position: pos})
	e.Set(component.Velocity2D{})
	e.Set(boxBody())

	return e
}

// seedSingleBox spawns one dynamic box entity at the origin and returns it.
func seedSingleBox(w *cardinal.World) cardinal.Entity {
	return spawnBoxAt(w, component.Vec2{})
}

// TestReconcileErrorDoesNotSkipLaterEntities exercises reconcile -> step -> writeback with real
// ECS handles. A failing entity must not abort the loop, and writeback must skip it so its
// pending ECS edit survives for the next reconcile attempt.
func TestReconcileErrorDoesNotSkipLaterEntities(t *testing.T) {
	t.Parallel()

	gravity := component.Vec2{}
	rt := NewRuntime(gravity, defaultFixedDT, defaultSubStepCount, 0)
	pendingTransformA := component.Transform2D{Position: component.Vec2{X: 50, Y: 7}}
	pendingVelocityA := component.Velocity2D{Linear: component.Vec2{X: 3, Y: 0}}

	w := cardinal.NewTestWorld(t, func(w *cardinal.World) {
		registerPhysicsWorld(w)
	})

	var entA, entB cardinal.Entity

	w.RunSystem(&runOnceSystem{func(w *cardinal.World) {
		entA = spawnBoxAt(w, component.Vec2{X: 50, Y: 0})
		entB = spawnBoxAt(w, component.Vec2{X: 50, Y: 0})
	}})

	idA, idB := entA.ID(), entB.ID()
	require.Less(t, idA, idB, "entity A must sort before entity B so A is reconciled first")

	w.RunSystem(&runOnceSystem{func(*cardinal.World) {
		require.NoError(t, rt.fullRebuildFromECS(entriesFromECS(entA, entB)))

		// A: invalid collider (no shapes) plus a pending transform/velocity edit.
		entA.Set(pendingTransformA)
		entA.Set(pendingVelocityA)
		entA.Set(component.NewPhysicsBody2D(component.BodyTypeDynamic))
		// B: teleport.
		entB.Set(component.Transform2D{Position: component.Vec2{X: 100, Y: 100}})

		require.Error(t, rt.reconcileFromECS(entriesFromECS(entA, entB)),
			"reconcile should fail for A's empty shapes")

		// Reconcile continued past A's error: B's Box2D body was teleported.
		posB := rt.world.BodyPosition(rt.bodies[idB].bodyID)
		requireXY(t, "B body after reconcile", posB.X, posB.Y, 100, 100)

		rt.stepWorld()
		rt.writeback(slices.Values([]cardinal.Entity{entA, entB}))

		// A's pending edit must survive: writeback skipped it.
		require.Equal(t, pendingTransformA, entA.Get[component.Transform2D](),
			"A's pending transform must survive (writeback skipped A)")
		require.Equal(t, pendingVelocityA, entA.Get[component.Velocity2D](),
			"A's pending velocity must survive (writeback skipped A)")

		// A's shadow must remain at the old state.
		wantShadowA := newShadowState(
			component.Transform2D{Position: component.Vec2{X: 50, Y: 0}},
			component.Velocity2D{},
			boxBody(),
		)
		require.Equal(t, wantShadowA, rt.bodies[idA].shadow, "A's shadow must stay at the old state")

		// B's teleport must stick through writeback.
		transformB := entB.Get[component.Transform2D]()
		requireXY(t, "B transform after writeback", transformB.Position.X, transformB.Position.Y, 100, 100)

		shadowB := rt.bodies[idB].shadow
		requireXY(t, "B shadow after writeback", shadowB.transform.Position.X, shadowB.transform.Position.Y, 100, 100)

		// Repair A: valid collider again, keep the pending edit.
		entA.Set(boxBody())
		require.NoError(t, rt.reconcileFromECS(entriesFromECS(entA, entB)),
			"follow-up reconcile with A repaired should succeed")
		rt.stepWorld()
		rt.writeback(slices.Values([]cardinal.Entity{entA, entB}))

		// A's edit was applied and writeback resumed: A moved by velocity * dt.
		transformA := entA.Get[component.Transform2D]()
		requireXY(t, "A transform after repair",
			transformA.Position.X, transformA.Position.Y,
			50+pendingVelocityA.Linear.X*defaultFixedDT, 7)
		require.Equal(t, pendingVelocityA, entA.Get[component.Velocity2D](),
			"A's velocity after writeback resumed")
		transformB = entB.Get[component.Transform2D]()
		requireXY(t, "B transform after repair", transformB.Position.X, transformB.Position.Y, 100, 100)
		require.Empty(t, rt.reconcileFailed, "reconcileFailed should be empty after successful reconcile")
	}})
}

// TestReconcileContinuesPastMultipleErrors verifies that reconcileFromECS processes every entry
// even when multiple entries fail, and that the returned error is an aggregate of all failures.
func TestReconcileContinuesPastMultipleErrors(t *testing.T) {
	t.Parallel()

	gravity := component.Vec2{}
	rt := NewRuntime(gravity, defaultFixedDT, defaultSubStepCount, 0)

	initial := []physicsEntry{
		{entityID: 1, transform: component.Transform2D{Position: component.Vec2{X: 0, Y: 0}},
			physicsBody: boxBody()},
		{entityID: 2, transform: component.Transform2D{Position: component.Vec2{X: 10, Y: 0}},
			physicsBody: boxBody()},
		{entityID: 3, transform: component.Transform2D{Position: component.Vec2{X: 20, Y: 0}},
			physicsBody: boxBody()},
	}
	require.NoError(t, rt.fullRebuildFromECS(initial))

	emptyBody := component.NewPhysicsBody2D(component.BodyTypeDynamic)
	entries := []physicsEntry{
		{entityID: 1, transform: component.Transform2D{Position: component.Vec2{X: 0, Y: 0}},
			physicsBody: emptyBody},
		{entityID: 2, transform: component.Transform2D{Position: component.Vec2{X: 100, Y: 0}},
			physicsBody: boxBody()},
		{entityID: 3, transform: component.Transform2D{Position: component.Vec2{X: 20, Y: 0}},
			physicsBody: emptyBody},
	}
	err := rt.reconcileFromECS(entries)
	require.Error(t, err, "expected error from entities 1 and 3")

	pos2 := rt.world.BodyPosition(rt.bodies[2].bodyID)
	requireXY(t, "entity 2 after reconcile", pos2.X, pos2.Y, 100, 0)

	_, failed1 := rt.reconcileFailed[cardinal.EntityID(1)]
	require.True(t, failed1, "entity 1 should be in reconcileFailed")

	_, failed3 := rt.reconcileFailed[cardinal.EntityID(3)]
	require.True(t, failed3, "entity 3 should be in reconcileFailed")

	_, failed2 := rt.reconcileFailed[cardinal.EntityID(2)]
	require.False(t, failed2, "entity 2 should not be in reconcileFailed")

	require.Contains(t, err.Error(), "entity 1v0:", "error should mention entity 1: %v", err)
	require.Contains(t, err.Error(), "entity 3v0:", "error should mention entity 3: %v", err)
}

// TestReconcileCreatePathErrorIncludesEntityID verifies that a create-path failure wraps its
// error with the entity ID so joined errors identify which entity needs repairing.
func TestReconcileCreatePathErrorIncludesEntityID(t *testing.T) {
	t.Parallel()

	gravity := component.Vec2{}
	rt := NewRuntime(gravity, defaultFixedDT, defaultSubStepCount, 0)

	require.NoError(t, rt.fullRebuildFromECS([]physicsEntry{
		{entityID: 1, transform: component.Transform2D{Position: component.Vec2{X: 0, Y: 0}},
			physicsBody: boxBody()},
	}))

	newID := cardinal.EntityID(99)
	entries := []physicsEntry{
		{entityID: newID, transform: component.Transform2D{Position: component.Vec2{X: 0, Y: 0}},
			velocity:    component.Velocity2D{Linear: component.Vec2{X: math.NaN()}},
			physicsBody: boxBody()},
	}
	err := rt.reconcileFromECS(entries)
	require.Error(t, err)
	require.Contains(t, err.Error(), fmt.Sprintf("entity %d", newID),
		"create-path error should include the entity id: %v", err)
	require.Contains(t, err.Error(), "velocity", "create-path error should name the failing field: %v", err)

	_, failed := rt.reconcileFailed[newID]
	require.True(t, failed, "entity %d should be in reconcileFailed", newID)
}

// TestReconcileFailureFreezesECSWhileBodyFalls pins the failed-body policy under nonzero gravity:
// when a body parameter edit fails validation, the existing Box2D body keeps falling while ECS
// stays frozen, and ECS jumps to the fallen position once the input is repaired.
func TestReconcileFailureFreezesECSWhileBodyFalls(t *testing.T) {
	t.Parallel()

	gravity := component.Vec2{X: 0, Y: -10}
	rt := NewRuntime(gravity, defaultFixedDT, defaultSubStepCount, 0)

	w := cardinal.NewTestWorld(t, func(w *cardinal.World) {
		registerPhysicsWorld(w)
	})

	var entA cardinal.Entity

	w.RunSystem(&runOnceSystem{func(w *cardinal.World) {
		entA = seedSingleBox(w)
	}})

	idA := entA.ID()

	w.RunSystem(&runOnceSystem{func(*cardinal.World) {
		require.NoError(t, rt.fullRebuildFromECS(entriesFromECS(entA)))

		invalidDamping := boxBody()
		invalidDamping.LinearDamping = math.NaN()
		entA.Set(invalidDamping)

		for range 3 {
			require.Error(t, rt.reconcileFromECS(entriesFromECS(entA)),
				"reconcile should fail each tick while damping is NaN")
			rt.stepWorld()
			rt.writeback(slices.Values([]cardinal.Entity{entA}))
			require.InDelta(t, 0, entA.Get[component.Transform2D]().Position.Y, 1e-9,
				"A's ECS transform must stay frozen while reconcile fails")
			require.Equal(t, component.Velocity2D{}, entA.Get[component.Velocity2D](),
				"A's ECS velocity must stay frozen while reconcile fails")
		}

		bodyY := rt.world.BodyPosition(rt.bodies[idA].bodyID).Y
		require.Less(t, bodyY, 0.0, "A's Box2D body should have fallen under gravity")

		_, failed := rt.reconcileFailed[idA]
		require.True(t, failed, "A should still be in reconcileFailed while damping is invalid")

		entA.Set(boxBody())
		require.NoError(t, rt.reconcileFromECS(entriesFromECS(entA)),
			"reconcile should succeed once damping is repaired")
		rt.stepWorld()
		rt.writeback(slices.Values([]cardinal.Entity{entA}))

		ecsY := entA.Get[component.Transform2D]().Position.Y
		require.InDelta(t, bodyY, ecsY, 0.5,
			"A's ECS transform should jump to the fallen Box2D position after repair")
		require.Empty(t, rt.reconcileFailed, "reconcileFailed should be empty after a successful reconcile")
	}})
}

// TestReconcileFailureRetainsInvalidMotion covers an invalid pending motion edit: a NaN Transform
// fails validation so the body keeps falling while ECS retains the NaN until repaired.
func TestReconcileFailureRetainsInvalidMotion(t *testing.T) {
	t.Parallel()

	gravity := component.Vec2{X: 0, Y: -10}
	rt := NewRuntime(gravity, defaultFixedDT, defaultSubStepCount, 0)

	w := cardinal.NewTestWorld(t, func(w *cardinal.World) {
		registerPhysicsWorld(w)
	})

	var entA cardinal.Entity

	w.RunSystem(&runOnceSystem{func(w *cardinal.World) {
		entA = seedSingleBox(w)
	}})

	w.RunSystem(&runOnceSystem{func(*cardinal.World) {
		require.NoError(t, rt.fullRebuildFromECS(entriesFromECS(entA)))

		entA.Set(component.Transform2D{Position: component.Vec2{X: math.NaN(), Y: 0}})

		require.Error(t, rt.reconcileFromECS(entriesFromECS(entA)),
			"reconcile should fail while transform is NaN")
		rt.stepWorld()
		rt.writeback(slices.Values([]cardinal.Entity{entA}))

		require.True(t, math.IsNaN(entA.Get[component.Transform2D]().Position.X),
			"A's NaN transform must stay in ECS while reconcile fails")
		_, failed := rt.reconcileFailed[entA.ID()]
		require.True(t, failed, "A should be in reconcileFailed while transform is invalid")

		require.Less(t, rt.world.BodyPosition(rt.bodies[entA.ID()].bodyID).Y, 0.0,
			"A's Box2D body should keep falling under gravity")

		entA.Set(component.Transform2D{Position: component.Vec2{}})
		require.NoError(t, rt.reconcileFromECS(entriesFromECS(entA)),
			"reconcile should succeed once transform is repaired")
		rt.stepWorld()
		rt.writeback(slices.Values([]cardinal.Entity{entA}))

		require.False(t, math.IsNaN(entA.Get[component.Transform2D]().Position.X),
			"A's ECS transform should be finite after repair")
		require.Empty(t, rt.reconcileFailed, "reconcileFailed should be empty after a successful reconcile")
	}})
}

// TestReconcileFailedClearedByRebuildAndReset covers the failure-set lifecycle contracts: both
// fullRebuildFromECS and Reset clear reconcileFailed so subsequent writeback resumes.
func TestReconcileFailedClearedByRebuildAndReset(t *testing.T) {
	t.Parallel()

	gravity := component.Vec2{X: 0, Y: -10}
	rt := NewRuntime(gravity, defaultFixedDT, defaultSubStepCount, 0)

	w := cardinal.NewTestWorld(t, func(w *cardinal.World) {
		registerPhysicsWorld(w)
	})

	var entA cardinal.Entity

	w.RunSystem(&runOnceSystem{func(w *cardinal.World) {
		entA = seedSingleBox(w)
	}})

	w.RunSystem(&runOnceSystem{func(*cardinal.World) {
		require.NoError(t, rt.fullRebuildFromECS(entriesFromECS(entA)))
		entA.Set(component.NewPhysicsBody2D(component.BodyTypeDynamic))
		require.Error(t, rt.reconcileFromECS(entriesFromECS(entA)))
		_, failed := rt.reconcileFailed[entA.ID()]
		require.True(t, failed, "A should be in reconcileFailed after the failed reconcile")

		entA.Set(boxBody())
		require.NoError(t, rt.fullRebuildFromECS(entriesFromECS(entA)))
		require.Empty(t, rt.reconcileFailed, "reconcileFailed should be cleared by fullRebuildFromECS")
		rt.stepWorld()
		rt.writeback(slices.Values([]cardinal.Entity{entA}))
		require.Less(t, entA.Get[component.Transform2D]().Position.Y, 0.0,
			"writeback should resume after rebuild (A falls under gravity)")

		entA.Set(component.NewPhysicsBody2D(component.BodyTypeDynamic))
		require.Error(t, rt.reconcileFromECS(entriesFromECS(entA)))
		_, failed = rt.reconcileFailed[entA.ID()]
		require.True(t, failed, "A should be in reconcileFailed again after the second failure")
		rt.Reset()
		require.Empty(t, rt.reconcileFailed, "reconcileFailed should be cleared by Reset")

		entA.Set(boxBody())
		require.NoError(t, rt.fullRebuildFromECS(entriesFromECS(entA)))
		require.Empty(t, rt.reconcileFailed, "reconcileFailed should stay empty after the fresh rebuild")
		rt.stepWorld()
		rt.writeback(slices.Values([]cardinal.Entity{entA}))
		require.Less(t, entA.Get[component.Transform2D]().Position.Y, 0.0,
			"writeback should resume after Reset + rebuild (A falls under gravity)")
	}})
}

// TestReconcileFailedRetainedOnDuplicateIDReturn verifies that a duplicate-ID early return does
// not clear the prior reconcileFailed set.
func TestReconcileFailedRetainedOnDuplicateIDReturn(t *testing.T) {
	t.Parallel()

	gravity := component.Vec2{}
	rt := NewRuntime(gravity, defaultFixedDT, defaultSubStepCount, 0)

	require.NoError(t, rt.fullRebuildFromECS([]physicsEntry{
		{entityID: 1, transform: component.Transform2D{Position: component.Vec2{X: 0, Y: 0}},
			physicsBody: boxBody()},
	}))

	emptyBody := component.NewPhysicsBody2D(component.BodyTypeDynamic)
	require.Error(t, rt.reconcileFromECS([]physicsEntry{
		{entityID: 1, transform: component.Transform2D{Position: component.Vec2{X: 0, Y: 0}},
			physicsBody: emptyBody},
	}))
	_, failedBefore := rt.reconcileFailed[cardinal.EntityID(1)]
	require.True(t, failedBefore, "entity 1 should be in reconcileFailed after the failed reconcile")

	dupErr := rt.reconcileFromECS([]physicsEntry{
		{entityID: 1, transform: component.Transform2D{Position: component.Vec2{X: 0, Y: 0}},
			physicsBody: boxBody()},
		{entityID: 1, transform: component.Transform2D{Position: component.Vec2{X: 5, Y: 0}},
			physicsBody: boxBody()},
	})
	require.Error(t, dupErr, "duplicate IDs should be rejected")
	require.Contains(t, dupErr.Error(), "duplicate entity_id 1v0")

	_, failedAfter := rt.reconcileFailed[cardinal.EntityID(1)]
	require.True(t, failedAfter, "entity 1 should remain in reconcileFailed after the duplicate-ID return")
}

// TestManualTransitionAlwaysZeroesBox2DVelocity verifies that transitioning a body to
// BodyTypeManual zeroes Box2D linear and angular velocity even when the shadow already reads
// zero (e.g. after Box2D moved the body during a failed-reconcile window).
func TestManualTransitionAlwaysZeroesBox2DVelocity(t *testing.T) {
	t.Parallel()

	rt := NewRuntime(component.Vec2{}, defaultFixedDT, defaultSubStepCount, 0)
	id := cardinal.EntityID(1)

	require.NoError(t, rt.fullRebuildFromECS([]physicsEntry{
		{
			entityID:    id,
			transform:   component.Transform2D{Position: component.Vec2{X: 1, Y: 0}},
			velocity:    component.Velocity2D{},
			physicsBody: boxBody(),
		},
	}))

	// Simulate Box2D acquiring velocity while shadow stays at zero (e.g. during a failed-reconcile window).
	bodyID := rt.bodies[id].bodyID
	rt.world.SetBodyLinearVelocity(bodyID, box2d.Vec2{X: 5, Y: 0})
	rt.world.SetBodyAngularVelocity(bodyID, 2)

	manualBody := component.NewPhysicsBody2D(component.BodyTypeManual, boxShape)
	require.NoError(t, rt.reconcileFromECS([]physicsEntry{
		{
			entityID:    id,
			transform:   component.Transform2D{Position: component.Vec2{X: 1, Y: 0}},
			velocity:    component.Velocity2D{},
			physicsBody: manualBody,
		},
	}))

	assert.Equal(t, box2d.Vec2{}, rt.world.BodyLinearVelocity(bodyID),
		"switching to Manual must zero Box2D linear velocity unconditionally")
	assert.Zero(t, rt.world.BodyAngularVelocity(bodyID),
		"switching to Manual must zero Box2D angular velocity unconditionally")

	posBefore := rt.world.BodyPosition(bodyID)
	for range 10 {
		rt.stepWorld()
	}

	posAfter := rt.world.BodyPosition(bodyID)
	requireXY(t, "manual body stays stationary after stepping", posAfter.X, posAfter.Y, posBefore.X, posBefore.Y)
}

// TestManualAndStaticTransitionRestoreDriftedPose verifies that transitioning a body to Manual or
// Static after a failed-reconcile window snaps Box2D back to ECS Transform2D even though shadow
// already matches ECS.
func TestManualAndStaticTransitionRestoreDriftedPose(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name       string
		targetType component.BodyType
	}{
		{name: "Manual", targetType: component.BodyTypeManual},
		{name: "Static", targetType: component.BodyTypeStatic},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			rt := NewRuntime(component.Vec2{X: 0, Y: -10}, defaultFixedDT, defaultSubStepCount, 0)
			id := cardinal.EntityID(1)
			startTransform := component.Transform2D{
				Position: component.Vec2{X: 0, Y: 10},
				Rotation: 0.25,
			}

			require.NoError(t, rt.fullRebuildFromECS([]physicsEntry{
				{
					entityID:    id,
					transform:   startTransform,
					velocity:    component.Velocity2D{},
					physicsBody: boxBody(),
				},
			}))

			// Give the body angular velocity before the failed-reconcile window so both position
			// and rotation drift in Box2D while ECS and shadow remain frozen at startTransform.
			bodyID := rt.bodies[id].bodyID
			rt.world.SetBodyAngularVelocity(bodyID, 3)

			invalidBody := boxBody()
			invalidBody.LinearDamping = -1

			for range 10 {
				require.Error(t, rt.reconcileFromECS([]physicsEntry{
					{
						entityID:    id,
						transform:   startTransform,
						velocity:    component.Velocity2D{},
						physicsBody: invalidBody,
					},
				}))
				rt.stepWorld()
			}

			drifted := rt.world.BodyPosition(bodyID)
			require.Less(t, drifted.Y, 9.9, "expected Box2D body to drift under gravity during failed reconcile")
			require.NotEqual(t, box2d.MakeRot(startTransform.Rotation), rt.world.BodyRotation(bodyID),
				"expected Box2D rotation to drift during failed reconcile")

			// Repair damping and switch to targetType while keeping startTransform.
			repaired := component.NewPhysicsBody2D(tc.targetType, boxShape)
			require.NoError(t, rt.reconcileFromECS([]physicsEntry{
				{
					entityID:    id,
					transform:   startTransform,
					velocity:    component.Velocity2D{},
					physicsBody: repaired,
				},
			}))

			pos := rt.world.BodyPosition(bodyID)
			requireXY(
				t,
				"pose snapped back to ECS transform",
				pos.X, pos.Y,
				startTransform.Position.X, startTransform.Position.Y,
			)
			assert.Equal(t, box2d.MakeRot(startTransform.Rotation), rt.world.BodyRotation(bodyID))

			for range 10 {
				rt.stepWorld()
			}

			posAfter := rt.world.BodyPosition(bodyID)
			requireXY(
				t,
				"pose stays pinned after stepping",
				posAfter.X, posAfter.Y,
				startTransform.Position.X, startTransform.Position.Y,
			)
		})
	}
}

func TestClassifyShapeDiff(t *testing.T) {
	t.Parallel()

	base := immutable.SliceOf(boxShape)

	t.Run("shared storage fast path", func(t *testing.T) {
		t.Parallel()
		assert.Equal(t, shapesUnchanged, classifyShapeDiff(base, base))
	})

	t.Run("distinct equal copy", func(t *testing.T) {
		t.Parallel()

		other := immutable.SliceOf(boxShape)
		assert.Equal(t, shapesUnchanged, classifyShapeDiff(base, other))
	})

	t.Run("mutable-only change", func(t *testing.T) {
		t.Parallel()

		mutated := boxShape
		mutated.Friction = 0.9
		mutated.Restitution = 0.5
		mutated.CategoryBits = 4
		other := immutable.SliceOf(mutated)
		assert.Equal(t, shapesMutableOnly, classifyShapeDiff(base, other))
	})

	t.Run("structural geometry change", func(t *testing.T) {
		t.Parallel()

		resized := boxShape
		resized.HalfExtents = component.Vec2{X: 1.5, Y: 0.5}
		other := immutable.SliceOf(resized)
		assert.Equal(t, shapesStructural, classifyShapeDiff(base, other))
	})

	t.Run("length change", func(t *testing.T) {
		t.Parallel()

		two := immutable.SliceOf(boxShape, boxShape)
		assert.Equal(t, shapesStructural, classifyShapeDiff(base, two))
	})
}

func TestEffectiveBox2DVelocity(t *testing.T) {
	t.Parallel()

	vel := component.Velocity2D{Linear: component.Vec2{X: 3, Y: -4}, Angular: 1.5}

	tests := []struct {
		name    string
		body    component.PhysicsBody2D
		wantLin box2d.Vec2
		wantAng float64
	}{
		{
			name:    "dynamic preserves linear and angular",
			body:    component.NewPhysicsBody2D(component.BodyTypeDynamic, boxShape),
			wantLin: box2d.Vec2{X: 3, Y: -4},
			wantAng: 1.5,
		},
		{
			name:    "kinematic preserves linear and angular",
			body:    component.NewPhysicsBody2D(component.BodyTypeKinematic, boxShape),
			wantLin: box2d.Vec2{X: 3, Y: -4},
			wantAng: 1.5,
		},
		{
			name: "fixed rotation zeroes angular only",
			body: func() component.PhysicsBody2D {
				pb := component.NewPhysicsBody2D(component.BodyTypeDynamic, boxShape)
				pb.FixedRotation = true

				return pb
			}(),
			wantLin: box2d.Vec2{X: 3, Y: -4},
			wantAng: 0,
		},
		{
			name:    "static zeroes both",
			body:    component.NewPhysicsBody2D(component.BodyTypeStatic, boxShape),
			wantLin: box2d.Vec2{},
			wantAng: 0,
		},
		{
			name:    "manual zeroes both",
			body:    component.NewPhysicsBody2D(component.BodyTypeManual, boxShape),
			wantLin: box2d.Vec2{},
			wantAng: 0,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			gotLin, gotAng := effectiveBox2DVelocity(tt.body, vel)
			assert.Equal(t, tt.wantLin, gotLin)
			assert.InDelta(t, tt.wantAng, gotAng, 1e-9)
		})
	}
}
