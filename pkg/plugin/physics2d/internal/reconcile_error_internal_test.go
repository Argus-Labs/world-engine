package internal

import (
	"fmt"
	"math"
	"testing"

	"github.com/argus-labs/world-engine/pkg/cardinal"
	"github.com/argus-labs/world-engine/pkg/cardinal/cardinaltest"
	"github.com/argus-labs/world-engine/pkg/plugin/physics2d/component"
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

type physicsTestHandles struct {
	t  cardinal.Component[component.Transform2D]
	v  cardinal.Component[component.Velocity2D]
	pb cardinal.Component[component.PhysicsBody2D]
}

func registerPhysicsWorld(w *cardinal.World) physicsTestHandles {
	return physicsTestHandles{
		t:  w.RegisterComponent[component.Transform2D](),
		v:  w.RegisterComponent[component.Velocity2D](),
		pb: w.RegisterComponent[component.PhysicsBody2D](),
	}
}

func (h physicsTestHandles) rebuildEntries(entities ...cardinal.EntityID) []PhysicsRebuildEntry {
	out := make([]PhysicsRebuildEntry, 0, len(entities))
	for _, eid := range entities {
		out = append(out, PhysicsRebuildEntry{
			EntityID:    eid,
			Transform:   *h.t.MustGet(eid),
			Velocity:    *h.v.MustGet(eid),
			PhysicsBody: *h.pb.MustGet(eid),
		})
	}

	return out
}

func (h physicsTestHandles) writebackEntries(entities ...cardinal.EntityID) []WritebackEntry {
	out := make([]WritebackEntry, 0, len(entities))
	for _, eid := range entities {
		out = append(out, WritebackEntry{
			ID:        eid,
			Transform: h.t.MustGet(eid),
			Velocity:  h.v.MustGet(eid),
			Body:      h.pb.MustGet(eid),
		})
	}

	return out
}

func (h physicsTestHandles) spawnBoxAt(w *cardinal.World, pos component.Vec2) cardinal.EntityID {
	eid := w.Create()
	h.t.Set(eid, component.Transform2D{Position: pos})
	h.v.Set(eid, component.Velocity2D{})
	h.pb.Set(eid, boxBody())

	return eid
}

func (h physicsTestHandles) seedSingleBox(w *cardinal.World) cardinal.EntityID {
	return h.spawnBoxAt(w, component.Vec2{})
}

func requireXY(t *testing.T, phase string, x, y, wantX, wantY float64) {
	t.Helper()
	require.InDelta(t, wantX, x, 1e-6, "%s: X = %.6f, want %.6f", phase, x, wantX)
	require.InDelta(t, wantY, y, 1e-6, "%s: Y = %.6f, want %.6f", phase, y, wantY)
}

func TestReconcileErrorDoesNotSkipLaterEntities(t *testing.T) {
	t.Parallel()

	gravity := component.Vec2{}
	rt := NewRuntime(gravity, defaultFixedDT, defaultSubStepCount, 0)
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
		require.NoError(t, rt.FullRebuildFromECS(gravity, h.rebuildEntries(idA, idB)))

		h.t.Set(idA, pendingTransformA)
		h.v.Set(idA, pendingVelocityA)
		h.pb.Set(idA, component.NewPhysicsBody2D(component.BodyTypeDynamic))
		h.t.Set(idB, component.Transform2D{Position: component.Vec2{X: 100, Y: 100}})

		require.Error(t, rt.ReconcileFromECS(h.rebuildEntries(idA, idB)),
			"reconcile should fail for A's empty shapes")

		posB := rt.World.BodyPosition(rt.Bodies[idB])
		requireXY(t, "B body after reconcile", posB.X, posB.Y, 100, 100)

		rt.Step()
		rt.WritebackFromStepResults(h.writebackEntries(idA, idB))

		require.Equal(t, pendingTransformA, *h.t.MustGet(idA),
			"A's pending transform must survive (writeback skipped A)")
		require.Equal(t, pendingVelocityA, *h.v.MustGet(idA),
			"A's pending velocity must survive (writeback skipped A)")

		wantShadowA := NewShadowState(
			component.Transform2D{Position: component.Vec2{X: 50, Y: 0}},
			component.Velocity2D{},
			boxBody(),
		)
		require.Equal(t, wantShadowA, rt.Shadow[idA], "A's shadow must stay at the old state")

		transformB := *h.t.MustGet(idB)
		requireXY(t, "B transform after writeback", transformB.Position.X, transformB.Position.Y, 100, 100)

		shadowB := rt.Shadow[idB]
		requireXY(t, "B shadow after writeback", shadowB.Transform.Position.X, shadowB.Transform.Position.Y, 100, 100)

		h.pb.Set(idA, boxBody())
		require.NoError(t, rt.ReconcileFromECS(h.rebuildEntries(idA, idB)),
			"follow-up reconcile with A repaired should succeed")
		rt.Step()
		rt.WritebackFromStepResults(h.writebackEntries(idA, idB))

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

func TestReconcileContinuesPastMultipleErrors(t *testing.T) {
	t.Parallel()

	gravity := component.Vec2{}
	rt := NewRuntime(gravity, defaultFixedDT, defaultSubStepCount, 0)

	initial := []PhysicsRebuildEntry{
		{EntityID: 1, Transform: component.Transform2D{Position: component.Vec2{X: 0, Y: 0}},
			PhysicsBody: boxBody()},
		{EntityID: 2, Transform: component.Transform2D{Position: component.Vec2{X: 10, Y: 0}},
			PhysicsBody: boxBody()},
		{EntityID: 3, Transform: component.Transform2D{Position: component.Vec2{X: 20, Y: 0}},
			PhysicsBody: boxBody()},
	}
	require.NoError(t, rt.FullRebuildFromECS(gravity, initial))

	emptyBody := component.NewPhysicsBody2D(component.BodyTypeDynamic)
	entries := []PhysicsRebuildEntry{
		{EntityID: 1, Transform: component.Transform2D{Position: component.Vec2{X: 0, Y: 0}},
			PhysicsBody: emptyBody},
		{EntityID: 2, Transform: component.Transform2D{Position: component.Vec2{X: 100, Y: 0}},
			PhysicsBody: boxBody()},
		{EntityID: 3, Transform: component.Transform2D{Position: component.Vec2{X: 20, Y: 0}},
			PhysicsBody: emptyBody},
	}
	err := rt.ReconcileFromECS(entries)
	require.Error(t, err, "expected error from entities 1 and 3")

	pos2 := rt.World.BodyPosition(rt.Bodies[2])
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

func TestReconcileCreatePathErrorIncludesEntityID(t *testing.T) {
	t.Parallel()

	gravity := component.Vec2{}
	rt := NewRuntime(gravity, defaultFixedDT, defaultSubStepCount, 0)

	require.NoError(t, rt.FullRebuildFromECS(gravity, []PhysicsRebuildEntry{
		{EntityID: 1, Transform: component.Transform2D{Position: component.Vec2{X: 0, Y: 0}},
			PhysicsBody: boxBody()},
	}))

	newID := cardinal.EntityID(99)
	entries := []PhysicsRebuildEntry{
		{EntityID: newID, Transform: component.Transform2D{Position: component.Vec2{X: 0, Y: 0}},
			Velocity:    component.Velocity2D{Linear: component.Vec2{X: math.NaN()}},
			PhysicsBody: boxBody()},
	}
	err := rt.ReconcileFromECS(entries)
	require.Error(t, err)
	require.Contains(t, err.Error(), fmt.Sprintf("entity %d", newID),
		"create-path error should include the entity id: %v", err)
	require.Contains(t, err.Error(), "velocity", "create-path error should name the failing field: %v", err)

	_, failed := rt.reconcileFailed[newID]
	require.True(t, failed, "entity %d should be in reconcileFailed", newID)
}

func TestReconcileFailureFreezesECSWhileBodyFalls(t *testing.T) {
	t.Parallel()

	gravity := component.Vec2{X: 0, Y: -10}
	rt := NewRuntime(gravity, defaultFixedDT, defaultSubStepCount, 0)

	var h physicsTestHandles

	w := cardinaltest.NewTestWorld(t, func(w *cardinal.World) {
		h = registerPhysicsWorld(w)
	})

	var idA cardinal.EntityID

	w.RunFunc(func(w *cardinal.World) {
		idA = h.seedSingleBox(w)
	})

	w.RunFunc(func(*cardinal.World) {
		require.NoError(t, rt.FullRebuildFromECS(gravity, h.rebuildEntries(idA)))

		invalidDamping := boxBody()
		invalidDamping.LinearDamping = math.NaN()
		h.pb.Set(idA, invalidDamping)

		for range 3 {
			require.Error(t, rt.ReconcileFromECS(h.rebuildEntries(idA)),
				"reconcile should fail each tick while damping is NaN")
			rt.Step()
			rt.WritebackFromStepResults(h.writebackEntries(idA))
			require.InDelta(t, 0, h.t.MustGet(idA).Position.Y, 1e-9,
				"A's ECS transform must stay frozen while reconcile fails")
			require.Equal(t, component.Velocity2D{}, *h.v.MustGet(idA),
				"A's ECS velocity must stay frozen while reconcile fails")
		}

		bodyY := rt.World.BodyPosition(rt.Bodies[idA]).Y
		require.Less(t, bodyY, 0.0, "A's Box2D body should have fallen under gravity")

		_, failed := rt.reconcileFailed[idA]
		require.True(t, failed, "A should still be in reconcileFailed while damping is invalid")

		h.pb.Set(idA, boxBody())
		require.NoError(t, rt.ReconcileFromECS(h.rebuildEntries(idA)),
			"reconcile should succeed once damping is repaired")
		rt.Step()
		rt.WritebackFromStepResults(h.writebackEntries(idA))

		ecsY := h.t.MustGet(idA).Position.Y
		require.InDelta(t, bodyY, ecsY, 0.5,
			"A's ECS transform should jump to the fallen Box2D position after repair")
		require.Empty(t, rt.reconcileFailed, "reconcileFailed should be empty after a successful reconcile")
	})
}

func TestReconcileFailureRetainsInvalidMotion(t *testing.T) {
	t.Parallel()

	gravity := component.Vec2{X: 0, Y: -10}
	rt := NewRuntime(gravity, defaultFixedDT, defaultSubStepCount, 0)

	var h physicsTestHandles

	w := cardinaltest.NewTestWorld(t, func(w *cardinal.World) {
		h = registerPhysicsWorld(w)
	})

	var idA cardinal.EntityID

	w.RunFunc(func(w *cardinal.World) {
		idA = h.seedSingleBox(w)
	})

	w.RunFunc(func(*cardinal.World) {
		require.NoError(t, rt.FullRebuildFromECS(gravity, h.rebuildEntries(idA)))

		h.t.Set(idA, component.Transform2D{Position: component.Vec2{X: math.NaN(), Y: 0}})

		require.Error(t, rt.ReconcileFromECS(h.rebuildEntries(idA)),
			"reconcile should fail while transform is NaN")
		rt.Step()
		rt.WritebackFromStepResults(h.writebackEntries(idA))

		require.True(t, math.IsNaN(h.t.MustGet(idA).Position.X),
			"A's NaN transform must stay in ECS while reconcile fails")
		_, failed := rt.reconcileFailed[idA]
		require.True(t, failed, "A should be in reconcileFailed while transform is invalid")

		require.Less(t, rt.World.BodyPosition(rt.Bodies[idA]).Y, 0.0,
			"A's Box2D body should keep falling under gravity")

		h.t.Set(idA, component.Transform2D{Position: component.Vec2{}})
		require.NoError(t, rt.ReconcileFromECS(h.rebuildEntries(idA)),
			"reconcile should succeed once transform is repaired")
		rt.Step()
		rt.WritebackFromStepResults(h.writebackEntries(idA))

		require.False(t, math.IsNaN(h.t.MustGet(idA).Position.X),
			"A's ECS transform should be finite after repair")
		require.Empty(t, rt.reconcileFailed, "reconcileFailed should be empty after a successful reconcile")
	})
}

func TestReconcileFailedClearedByRebuildAndReset(t *testing.T) {
	t.Parallel()

	gravity := component.Vec2{X: 0, Y: -10}
	rt := NewRuntime(gravity, defaultFixedDT, defaultSubStepCount, 0)

	var h physicsTestHandles

	w := cardinaltest.NewTestWorld(t, func(w *cardinal.World) {
		h = registerPhysicsWorld(w)
	})

	var idA cardinal.EntityID

	w.RunFunc(func(w *cardinal.World) {
		idA = h.seedSingleBox(w)
	})

	w.RunFunc(func(*cardinal.World) {
		require.NoError(t, rt.FullRebuildFromECS(gravity, h.rebuildEntries(idA)))
		h.pb.Set(idA, component.NewPhysicsBody2D(component.BodyTypeDynamic))
		require.Error(t, rt.ReconcileFromECS(h.rebuildEntries(idA)))
		_, failed := rt.reconcileFailed[idA]
		require.True(t, failed, "A should be in reconcileFailed after the failed reconcile")

		h.pb.Set(idA, boxBody())
		require.NoError(t, rt.FullRebuildFromECS(gravity, h.rebuildEntries(idA)))
		require.Empty(t, rt.reconcileFailed, "reconcileFailed should be cleared by FullRebuildFromECS")
		rt.Step()
		rt.WritebackFromStepResults(h.writebackEntries(idA))
		require.Less(t, h.t.MustGet(idA).Position.Y, 0.0,
			"writeback should resume after rebuild (A falls under gravity)")

		h.pb.Set(idA, component.NewPhysicsBody2D(component.BodyTypeDynamic))
		require.Error(t, rt.ReconcileFromECS(h.rebuildEntries(idA)))
		_, failed = rt.reconcileFailed[idA]
		require.True(t, failed, "A should be in reconcileFailed again after the second failure")
		rt.Reset()
		require.Empty(t, rt.reconcileFailed, "reconcileFailed should be cleared by Reset")

		h.pb.Set(idA, boxBody())
		require.NoError(t, rt.FullRebuildFromECS(gravity, h.rebuildEntries(idA)))
		require.Empty(t, rt.reconcileFailed, "reconcileFailed should stay empty after the fresh rebuild")
		rt.Step()
		rt.WritebackFromStepResults(h.writebackEntries(idA))
		require.Less(t, h.t.MustGet(idA).Position.Y, 0.0,
			"writeback should resume after Reset + rebuild (A falls under gravity)")
	})
}

func TestReconcileFailedRetainedOnDuplicateIDReturn(t *testing.T) {
	t.Parallel()

	gravity := component.Vec2{}
	rt := NewRuntime(gravity, defaultFixedDT, defaultSubStepCount, 0)

	require.NoError(t, rt.FullRebuildFromECS(gravity, []PhysicsRebuildEntry{
		{EntityID: 1, Transform: component.Transform2D{Position: component.Vec2{X: 0, Y: 0}},
			PhysicsBody: boxBody()},
	}))

	emptyBody := component.NewPhysicsBody2D(component.BodyTypeDynamic)
	require.Error(t, rt.ReconcileFromECS([]PhysicsRebuildEntry{
		{EntityID: 1, Transform: component.Transform2D{Position: component.Vec2{X: 0, Y: 0}},
			PhysicsBody: emptyBody},
	}))
	_, failedBefore := rt.reconcileFailed[cardinal.EntityID(1)]
	require.True(t, failedBefore, "entity 1 should be in reconcileFailed after the failed reconcile")

	dupErr := rt.ReconcileFromECS([]PhysicsRebuildEntry{
		{EntityID: 1, Transform: component.Transform2D{Position: component.Vec2{X: 0, Y: 0}},
			PhysicsBody: boxBody()},
		{EntityID: 1, Transform: component.Transform2D{Position: component.Vec2{X: 5, Y: 0}},
			PhysicsBody: boxBody()},
	})
	require.Error(t, dupErr, "duplicate IDs should be rejected")
	require.Contains(t, dupErr.Error(), "duplicate entity_id 1v0")

	_, failedAfter := rt.reconcileFailed[cardinal.EntityID(1)]
	require.True(t, failedAfter, "entity 1 should remain in reconcileFailed after the duplicate-ID return")
}
