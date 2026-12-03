package physics2d

import (
	"fmt"
	"math"
	"testing"

	"github.com/argus-labs/world-engine/pkg/box2d"
	"github.com/argus-labs/world-engine/pkg/cardinal"
	"github.com/argus-labs/world-engine/pkg/cardinal/cardinaltest"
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

// physicsTestHandles are the component handles and body query a test world registers for the
// runtime under test.
type physicsTestHandles struct {
	t      cardinal.Component[component.Transform2D]
	v      cardinal.Component[component.Velocity2D]
	pb     cardinal.Component[component.PhysicsBody2D]
	bodies bodyQuery
}

// entries reads the authoritative physics components off each entity in the given order.
func (h physicsTestHandles) entries(ids ...cardinal.EntityID) []physicsEntry {
	out := make([]physicsEntry, 0, len(ids))
	for _, id := range ids {
		out = append(out, physicsEntry{
			entityID:    id,
			transform:   *h.t.MustGet(id),
			velocity:    *h.v.MustGet(id),
			physicsBody: *h.pb.MustGet(id),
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

// registerPhysicsWorld registers the three physics components on a test world and returns their
// handles.
func registerPhysicsWorld(w *cardinal.World) physicsTestHandles {
	h := physicsTestHandles{
		t:  w.RegisterComponent[component.Transform2D](),
		v:  w.RegisterComponent[component.Velocity2D](),
		pb: w.RegisterComponent[component.PhysicsBody2D](),
	}
	h.bodies = cardinal.Query3(h.t, h.v, h.pb)

	return h
}

// spawnBoxAt creates a dynamic box entity at pos and returns its ID.
func (h physicsTestHandles) spawnBoxAt(w *cardinal.World, pos component.Vec2) cardinal.EntityID {
	id := w.Create()
	h.t.Set(id, component.Transform2D{Position: pos})
	h.v.Set(id, component.Velocity2D{})
	h.pb.Set(id, boxBody())

	return id
}

// seedSingleBox spawns one dynamic box entity at the origin and returns its ID.
func (h physicsTestHandles) seedSingleBox(w *cardinal.World) cardinal.EntityID {
	return h.spawnBoxAt(w, component.Vec2{})
}

// TestReconcileErrorDoesNotSkipLaterEntities exercises reconcile -> step -> writeback with real
// ECS handles. A failing entity must not abort the loop, and writeback must skip it so its
// pending ECS edit survives for the next reconcile attempt.
func TestReconcileErrorDoesNotSkipLaterEntities(t *testing.T) {
	t.Parallel()

	gravity := component.Vec2{}
	rt := newRuntime(gravity, defaultFixedDT, defaultSubStepCount, 0)
	pendingTransformA := component.Transform2D{Position: component.Vec2{X: 50, Y: 7}}
	pendingVelocityA := component.Velocity2D{Linear: component.Vec2{X: 3, Y: 0}}

	var h physicsTestHandles

	w := cardinaltest.NewTestWorld(t, func(w *cardinal.World) {
		h = registerPhysicsWorld(w)
	})

	var idA, idB cardinal.EntityID

	w.RunFunc(func(w *cardinal.World) {
		idA = h.spawnBoxAt(w, component.Vec2{X: 50, Y: 0})
		idB = h.spawnBoxAt(w, component.Vec2{X: 50, Y: 0})
	})

	require.Less(t, idA, idB, "entity A must sort before entity B so A is reconciled first")

	w.RunFunc(func(*cardinal.World) {
		require.NoError(t, rt.fullRebuildFromECS(h.entries(idA, idB)))

		// A: invalid collider (no shapes) plus a pending transform/velocity edit.
		h.t.Set(idA, pendingTransformA)
		h.v.Set(idA, pendingVelocityA)
		h.pb.Set(idA, component.NewPhysicsBody2D(component.BodyTypeDynamic))
		// B: teleport.
		h.t.Set(idB, component.Transform2D{Position: component.Vec2{X: 100, Y: 100}})

		require.Error(t, rt.reconcileFromECS(h.entries(idA, idB)),
			"reconcile should fail for A's empty shapes")

		// Reconcile continued past A's error: B's Box2D body was teleported.
		posB := rt.world.BodyPosition(rt.bodies[idB].bodyID)
		requireXY(t, "B body after reconcile", posB.X, posB.Y, 100, 100)

		rt.stepWorld()
		rt.writeback(h.bodies)

		// A's pending edit must survive: writeback skipped it.
		require.Equal(t, pendingTransformA, *h.t.MustGet(idA),
			"A's pending transform must survive (writeback skipped A)")
		require.Equal(t, pendingVelocityA, *h.v.MustGet(idA),
			"A's pending velocity must survive (writeback skipped A)")

		// A's shadow must remain at the old state.
		wantShadowA := newShadowState(
			component.Transform2D{Position: component.Vec2{X: 50, Y: 0}},
			component.Velocity2D{},
			boxBody(),
		)
		require.Equal(t, wantShadowA, rt.bodies[idA].shadow, "A's shadow must stay at the old state")

		// B's teleport must stick through writeback.
		transformB := *h.t.MustGet(idB)
		requireXY(t, "B transform after writeback", transformB.Position.X, transformB.Position.Y, 100, 100)

		shadowB := rt.bodies[idB].shadow
		requireXY(t, "B shadow after writeback", shadowB.transform.Position.X, shadowB.transform.Position.Y, 100, 100)

		// Repair A: valid collider again, keep the pending edit.
		h.pb.Set(idA, boxBody())
		require.NoError(t, rt.reconcileFromECS(h.entries(idA, idB)),
			"follow-up reconcile with A repaired should succeed")
		rt.stepWorld()
		rt.writeback(h.bodies)

		// A's edit was applied and writeback resumed: A moved by velocity * dt.
		transformA := *h.t.MustGet(idA)
		requireXY(t, "A transform after repair",
			transformA.Position.X, transformA.Position.Y,
			50+pendingVelocityA.Linear.X*defaultFixedDT, 7)
		require.Equal(t, pendingVelocityA, *h.v.MustGet(idA),
			"A's velocity after writeback resumed")
		transformB = *h.t.MustGet(idB)
		requireXY(t, "B transform after repair", transformB.Position.X, transformB.Position.Y, 100, 100)
		require.Empty(t, rt.reconcileFailed, "reconcileFailed should be empty after successful reconcile")
	})
}

// TestReconcileContinuesPastMultipleErrors verifies that reconcileFromECS processes every entry
// even when multiple entries fail, and that the returned error is an aggregate of all failures.
func TestReconcileContinuesPastMultipleErrors(t *testing.T) {
	t.Parallel()

	gravity := component.Vec2{}
	rt := newRuntime(gravity, defaultFixedDT, defaultSubStepCount, 0)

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
	rt := newRuntime(gravity, defaultFixedDT, defaultSubStepCount, 0)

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
	rt := newRuntime(gravity, defaultFixedDT, defaultSubStepCount, 0)

	var h physicsTestHandles

	w := cardinaltest.NewTestWorld(t, func(w *cardinal.World) {
		h = registerPhysicsWorld(w)
	})

	var idA cardinal.EntityID

	w.RunFunc(func(w *cardinal.World) {
		idA = h.seedSingleBox(w)
	})

	w.RunFunc(func(*cardinal.World) {
		require.NoError(t, rt.fullRebuildFromECS(h.entries(idA)))

		invalidDamping := boxBody()
		invalidDamping.LinearDamping = math.NaN()
		h.pb.Set(idA, invalidDamping)

		for range 3 {
			require.Error(t, rt.reconcileFromECS(h.entries(idA)),
				"reconcile should fail each tick while damping is NaN")
			rt.stepWorld()
			rt.writeback(h.bodies)
			require.InDelta(t, 0, h.t.MustGet(idA).Position.Y, 1e-9,
				"A's ECS transform must stay frozen while reconcile fails")
			require.Equal(t, component.Velocity2D{}, *h.v.MustGet(idA),
				"A's ECS velocity must stay frozen while reconcile fails")
		}

		bodyY := rt.world.BodyPosition(rt.bodies[idA].bodyID).Y
		require.Less(t, bodyY, 0.0, "A's Box2D body should have fallen under gravity")

		_, failed := rt.reconcileFailed[idA]
		require.True(t, failed, "A should still be in reconcileFailed while damping is invalid")

		h.pb.Set(idA, boxBody())
		require.NoError(t, rt.reconcileFromECS(h.entries(idA)),
			"reconcile should succeed once damping is repaired")
		rt.stepWorld()
		rt.writeback(h.bodies)

		ecsY := h.t.MustGet(idA).Position.Y
		require.InDelta(t, bodyY, ecsY, 0.5,
			"A's ECS transform should jump to the fallen Box2D position after repair")
		require.Empty(t, rt.reconcileFailed, "reconcileFailed should be empty after a successful reconcile")
	})
}

// TestReconcileFailureRetainsInvalidMotion covers an invalid pending motion edit: a NaN Transform
// fails validation so the body keeps falling while ECS retains the NaN until repaired.
func TestReconcileFailureRetainsInvalidMotion(t *testing.T) {
	t.Parallel()

	gravity := component.Vec2{X: 0, Y: -10}
	rt := newRuntime(gravity, defaultFixedDT, defaultSubStepCount, 0)

	var h physicsTestHandles

	w := cardinaltest.NewTestWorld(t, func(w *cardinal.World) {
		h = registerPhysicsWorld(w)
	})

	var idA cardinal.EntityID

	w.RunFunc(func(w *cardinal.World) {
		idA = h.seedSingleBox(w)
	})

	w.RunFunc(func(*cardinal.World) {
		require.NoError(t, rt.fullRebuildFromECS(h.entries(idA)))

		h.t.Set(idA, component.Transform2D{Position: component.Vec2{X: math.NaN(), Y: 0}})

		require.Error(t, rt.reconcileFromECS(h.entries(idA)),
			"reconcile should fail while transform is NaN")
		rt.stepWorld()
		rt.writeback(h.bodies)

		require.True(t, math.IsNaN(h.t.MustGet(idA).Position.X),
			"A's NaN transform must stay in ECS while reconcile fails")
		_, failed := rt.reconcileFailed[idA]
		require.True(t, failed, "A should be in reconcileFailed while transform is invalid")

		require.Less(t, rt.world.BodyPosition(rt.bodies[idA].bodyID).Y, 0.0,
			"A's Box2D body should keep falling under gravity")

		h.t.Set(idA, component.Transform2D{Position: component.Vec2{}})
		require.NoError(t, rt.reconcileFromECS(h.entries(idA)),
			"reconcile should succeed once transform is repaired")
		rt.stepWorld()
		rt.writeback(h.bodies)

		require.False(t, math.IsNaN(h.t.MustGet(idA).Position.X),
			"A's ECS transform should be finite after repair")
		require.Empty(t, rt.reconcileFailed, "reconcileFailed should be empty after a successful reconcile")
	})
}

// TestReconcileFailedClearedByRebuildAndReset covers the failure-set lifecycle contracts: both
// fullRebuildFromECS and Reset clear reconcileFailed so subsequent writeback resumes.
func TestReconcileFailedClearedByRebuildAndReset(t *testing.T) {
	t.Parallel()

	gravity := component.Vec2{X: 0, Y: -10}
	rt := newRuntime(gravity, defaultFixedDT, defaultSubStepCount, 0)

	var h physicsTestHandles

	w := cardinaltest.NewTestWorld(t, func(w *cardinal.World) {
		h = registerPhysicsWorld(w)
	})

	var idA cardinal.EntityID

	w.RunFunc(func(w *cardinal.World) {
		idA = h.seedSingleBox(w)
	})

	w.RunFunc(func(*cardinal.World) {
		require.NoError(t, rt.fullRebuildFromECS(h.entries(idA)))
		h.pb.Set(idA, component.NewPhysicsBody2D(component.BodyTypeDynamic))
		require.Error(t, rt.reconcileFromECS(h.entries(idA)))
		_, failed := rt.reconcileFailed[idA]
		require.True(t, failed, "A should be in reconcileFailed after the failed reconcile")

		h.pb.Set(idA, boxBody())
		require.NoError(t, rt.fullRebuildFromECS(h.entries(idA)))
		require.Empty(t, rt.reconcileFailed, "reconcileFailed should be cleared by fullRebuildFromECS")
		rt.stepWorld()
		rt.writeback(h.bodies)
		require.Less(t, h.t.MustGet(idA).Position.Y, 0.0,
			"writeback should resume after rebuild (A falls under gravity)")

		h.pb.Set(idA, component.NewPhysicsBody2D(component.BodyTypeDynamic))
		require.Error(t, rt.reconcileFromECS(h.entries(idA)))
		_, failed = rt.reconcileFailed[idA]
		require.True(t, failed, "A should be in reconcileFailed again after the second failure")
		rt.reset()
		require.Empty(t, rt.reconcileFailed, "reconcileFailed should be cleared by Reset")

		h.pb.Set(idA, boxBody())
		require.NoError(t, rt.fullRebuildFromECS(h.entries(idA)))
		require.Empty(t, rt.reconcileFailed, "reconcileFailed should stay empty after the fresh rebuild")
		rt.stepWorld()
		rt.writeback(h.bodies)
		require.Less(t, h.t.MustGet(idA).Position.Y, 0.0,
			"writeback should resume after Reset + rebuild (A falls under gravity)")
	})
}

// TestReconcileFailedRetainedOnDuplicateIDReturn verifies that a duplicate-ID early return does
// not clear the prior reconcileFailed set.
func TestReconcileFailedRetainedOnDuplicateIDReturn(t *testing.T) {
	t.Parallel()

	gravity := component.Vec2{}
	rt := newRuntime(gravity, defaultFixedDT, defaultSubStepCount, 0)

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

	rt := newRuntime(component.Vec2{}, defaultFixedDT, defaultSubStepCount, 0)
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

			rt := newRuntime(component.Vec2{X: 0, Y: -10}, defaultFixedDT, defaultSubStepCount, 0)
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

	base := shapeSlice{boxShape}

	t.Run("same slice", func(t *testing.T) {
		t.Parallel()
		assert.Equal(t, shapesUnchanged, classifyShapeDiff(base, base))
	})

	t.Run("distinct equal copy", func(t *testing.T) {
		t.Parallel()

		other := shapeSlice{boxShape}
		assert.Equal(t, shapesUnchanged, classifyShapeDiff(base, other))
	})

	t.Run("mutable-only change", func(t *testing.T) {
		t.Parallel()

		mutated := boxShape
		mutated.Friction = 0.9
		mutated.Restitution = 0.5
		mutated.CategoryBits = 4
		other := shapeSlice{mutated}
		assert.Equal(t, shapesMutableOnly, classifyShapeDiff(base, other))
	})

	t.Run("structural geometry change", func(t *testing.T) {
		t.Parallel()

		resized := boxShape
		resized.HalfExtents = component.Vec2{X: 1.5, Y: 0.5}
		other := shapeSlice{resized}
		assert.Equal(t, shapesStructural, classifyShapeDiff(base, other))
	})

	t.Run("structural change after mutable change", func(t *testing.T) {
		t.Parallel()

		mutated := boxShape
		mutated.Friction = 0.9
		resized := boxShape
		resized.HalfExtents = component.Vec2{X: 1.5, Y: 0.5}
		assert.Equal(t, shapesStructural,
			classifyShapeDiff(shapeSlice{boxShape, boxShape}, shapeSlice{mutated, resized}))
	})

	t.Run("length change", func(t *testing.T) {
		t.Parallel()

		two := shapeSlice{boxShape, boxShape}
		assert.Equal(t, shapesStructural, classifyShapeDiff(base, two))
	})

	t.Run("shadow detects in-place edits to live shapes", func(t *testing.T) {
		t.Parallel()

		chain := component.ColliderShape{
			ShapeType:   component.ShapeTypeStaticChain,
			ChainPoints: []component.Vec2{{X: 0, Y: 0}, {X: 1, Y: 0}, {X: 2, Y: 1}},
		}
		live := component.NewPhysicsBody2D(component.BodyTypeStatic, boxShape, chain)
		shadow := newShadowState(component.Transform2D{}, component.Velocity2D{}, live)

		live.Shapes[0].Friction = 0.9
		assert.Equal(t, shapesMutableOnly, classifyShapeDiff(shadow.physicsBody.Shapes, live.Shapes),
			"an in-place friction edit must not reach the shadow")

		live.Shapes[1].ChainPoints[2] = component.Vec2{X: 2, Y: 2}
		assert.Equal(t, shapesStructural, classifyShapeDiff(shadow.physicsBody.Shapes, live.Shapes),
			"an in-place chain point edit must not reach the shadow")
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
