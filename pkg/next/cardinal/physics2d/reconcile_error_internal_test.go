package physics2d_test

// The old runtime kept simulating a body whose components stopped passing validation and froze
// its rows until they were repaired. The module does neither: an entity whose components fail
// Validate has no body, as if it lacked the component, until they change. These tests pin that
// through the public surface and the test-only accessors; none of them reaches into the engine.

import (
	"fmt"
	"log/slog"
	"math"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/pkg/box2d"
	"github.com/argus-labs/world-engine/pkg/next/cardinal"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/cardinaltest"
	physics "github.com/argus-labs/world-engine/pkg/next/cardinal/physics2d"
)

// reconcileBoxBody returns a dynamic body with the shared unit box and the usual defaults.
func reconcileBoxBody() physics.PhysicsBody2D {
	return physics.NewPhysicsBody2D(physics.BodyTypeDynamic, miscUnitBox())
}

// requireXY compares a coordinate pair with the expected values, labelling the assertion with a
// phase so that a failure names the stage it came from.
func requireXY(t *testing.T, phase string, got physics.Vec2, wantX, wantY float64) {
	t.Helper()
	require.InDelta(t, wantX, got.X, 1e-9, "%s: X = %.9f, want %.9f", phase, got.X, wantX)
	require.InDelta(t, wantY, got.Y, 1e-9, "%s: Y = %.9f, want %.9f", phase, got.Y, wantY)
}

// TestReconcileErrorDoesNotSkipLaterEntities exercises sync, step and write-back around an entity
// whose components stop passing Validate. The failing entity must not stop the entities after it
// from being processed, and nothing may write its rows: the edit the game made stays in the
// tables and is what the body is built from once the entity is repaired.
func TestReconcileErrorDoesNotSkipLaterEntities(t *testing.T) {
	t.Parallel()

	pendingTransformA := physics.Transform2D{Position: vec(50, 7)}
	pendingVelocityA := physics.Velocity2D{Linear: vec(3, 0)}

	h := newWorld(t, withZeroGravity())
	a := h.spawn("a", 50, 0, reconcileBoxBody())
	b := h.spawn("b", 50, 20, reconcileBoxBody())
	require.Less(t, a, b, "entity A must sort before entity B so A is processed first")

	h.tick()

	// A: an invalid collider (no shapes) plus a pending transform and velocity edit.
	cardinaltest.Set(h.w, a, pendingTransformA)
	cardinaltest.Set(h.w, a, pendingVelocityA)
	cardinaltest.Set(h.w, a, physics.NewPhysicsBody2D(physics.BodyTypeDynamic))
	// B: a teleport.
	h.setPos(b, 100, 100)

	h.tick()

	engine := miscEngineBodies(h, a, b)
	require.False(t, engine[0].Exists, "A has no body while it has no shapes")
	require.Contains(t, engine[0].Rejected, "shapes", "A is rejected for its empty shape list")

	// The step went on past A: B's Box2D body was teleported.
	require.True(t, engine[1].Exists)
	requireXY(t, "B body after the step", engine[1].Position, 100, 100)

	// A's pending edit must survive: nothing writes the rows of an entity without a body.
	require.Equal(t, pendingTransformA, h.transform(a), "A's pending transform must survive")
	require.Equal(t, pendingVelocityA, h.velocity(a), "A's pending velocity must survive")

	// B's teleport must stick through the write-back.
	requireXY(t, "B transform after the write-back", h.pos(b), 100, 100)

	// Repair A: a valid collider again, with the pending edit still in the tables.
	cardinaltest.Set(h.w, a, reconcileBoxBody())
	h.tick()

	engine = miscEngineBodies(h, a, b)
	require.True(t, engine[0].Exists, "A is simulated again once repaired")
	require.Empty(t, engine[0].Rejected)
	require.Empty(t, engine[1].Rejected)

	// A's edit was applied and the write-back resumed: A moved by its velocity for one tick.
	requireXY(t, "A transform after the repair", h.pos(a), 50+pendingVelocityA.Linear.X/tickRate, 7)
	require.Equal(t, pendingVelocityA, h.velocity(a), "A's velocity once the write-back resumed")
	requireXY(t, "B transform after the repair", h.pos(b), 100, 100)
}

// TestReconcileContinuesPastMultipleErrors verifies that the step processes every entity when
// several fail, and that each failure is logged once with the entity it is about.
func TestReconcileContinuesPastMultipleErrors(t *testing.T) {
	t.Parallel()

	sink := &miscLogSink{}
	h := miscNewWorldLogged(t, sink, withZeroGravity())

	first := h.spawn("first", 0, 0, reconcileBoxBody())
	second := h.spawn("second", 10, 0, reconcileBoxBody())
	third := h.spawn("third", 20, 0, reconcileBoxBody())
	h.tick()
	require.Empty(t, sink.records, "three valid bodies log nothing")

	emptyBody := physics.NewPhysicsBody2D(physics.BodyTypeDynamic)
	cardinaltest.Set(h.w, first, emptyBody)
	h.setPos(second, 100, 0)
	cardinaltest.Set(h.w, third, emptyBody)
	h.tick()

	engine := miscEngineBodies(h, first, second, third)
	require.True(t, engine[1].Exists)
	requireXY(t, "the second entity after the step", engine[1].Position, 100, 0)

	assert.False(t, engine[0].Exists, "the first entity is rejected")
	assert.Contains(t, engine[0].Rejected, "shapes")
	assert.False(t, engine[2].Exists, "the third entity is rejected")
	assert.Contains(t, engine[2].Rejected, "shapes")
	assert.Empty(t, engine[1].Rejected, "the second entity is not rejected")

	// Staying invalid for more ticks logs nothing more.
	h.tickN(5)

	for _, id := range []cardinal.Entity{first, third} {
		records := sink.about(id)
		require.Len(t, records, 1, "%s is reported once", h.label(id))
		assert.Equal(t, slog.LevelError, records[0].Level)
		assert.Contains(t, records[0].Attrs["error"].String(), "shapes", "the record names the failing field")
	}

	assert.Empty(t, sink.about(second), "nothing is logged about the entity that stayed valid")
}

// TestReconcileCreatePathErrorIncludesEntityID verifies that an entity that is invalid from the
// moment it is spawned is reported with its entity and the field that failed.
func TestReconcileCreatePathErrorIncludesEntityID(t *testing.T) {
	t.Parallel()

	sink := &miscLogSink{}
	h := miscNewWorldLogged(t, sink, withZeroGravity())

	h.spawn("valid", 0, 0, reconcileBoxBody())
	h.tick()

	// Spawned past the helper's finiteness watch: the NaN is the point.
	invalid := miscSpawnUnwatched(h, "invalid", physics.Transform2D{},
		physics.Velocity2D{Linear: vec(math.NaN(), 0)}, reconcileBoxBody())
	miscTickNoAbort(h, "spawning an entity with a NaN velocity")

	engine := miscPerShard(h, func(q physics.Query) miscEngineBody { return miscReadBody(q, invalid) })
	for shard, got := range engine {
		assert.False(t, got.Exists, "shard %d: the entity has no body", shard)
		assert.Contains(t, got.Rejected, "velocity", "shard %d: the rejection names the failing field", shard)
	}

	records := sink.about(invalid)
	require.Len(t, records, 1, "the new entity is reported once")
	assert.Contains(t, records[0].Attrs["error"].String(), "velocity", "the record names the failing field")
	assert.Equal(t, [2]int{2, 1}, miscTracked(h), "two records, one body")
}

// TestReconcileFailureFreezesComponentsWithoutABody pins what an invalid parameter edit does to a
// falling body: the body is taken out of Box2D and its rows stay exactly as they were, however
// long the edit stands, and repairing it resumes the fall from those rows. The old runtime kept
// the hidden body falling and jumped the rows to it on repair.
func TestReconcileFailureFreezesComponentsWithoutABody(t *testing.T) {
	t.Parallel()

	const invalidTicks = 30

	h := newWorld(t)
	a := h.spawn("a", 0, 0, reconcileBoxBody())
	h.tick()
	require.Less(t, h.pos(a).Y, 0.0, "A falls before the edit")

	frozen := miscMotionBits(h, a)
	frozenY := h.pos(a).Y

	h.editBody(a, func(pb *physics.PhysicsBody2D) { pb.LinearDamping = math.NaN() })

	for range invalidTicks {
		h.tick()
		require.Equal(t, frozen, miscMotionBits(h, a), "A's rows must stay as they were while its damping is NaN")
	}

	got := miscEngineBodyOf(h, a)
	require.False(t, got.Exists, "A has no Box2D body while its damping is NaN")
	require.Contains(t, got.Rejected, "linear_damping")

	h.editBody(a, func(pb *physics.PhysicsBody2D) { pb.LinearDamping = 0 })
	h.tick()

	got = miscEngineBodyOf(h, a)
	require.True(t, got.Exists, "A is simulated again once its damping is repaired")
	require.Empty(t, got.Rejected)

	// A hidden body would have fallen more than a metre in those ticks. A resumes from its rows.
	y := h.pos(a).Y
	require.Less(t, y, frozenY, "A falls again after the repair")
	require.InDelta(t, frozenY, y, 0.02, "A resumes from the frozen pose, not from where a hidden body would be")
}

// TestReconcileFailureRetainsInvalidMotion covers an invalid motion edit: a NaN Transform2D takes
// the body out of the simulation, and the NaN stays in the table until the game repairs it.
func TestReconcileFailureRetainsInvalidMotion(t *testing.T) {
	t.Parallel()

	h := newWorld(t)
	a := miscSpawnUnwatched(h, "a", physics.Transform2D{}, physics.Velocity2D{}, reconcileBoxBody())
	h.tick()
	require.Less(t, h.pos(a).Y, 0.0, "A falls before the edit")

	cardinaltest.Set(h.w, a, physics.Transform2D{Position: vec(math.NaN(), 0)})
	miscTickNNoAbort(h, 3, "stepping with a NaN transform in the table")

	require.True(t, math.IsNaN(h.pos(a).X), "A's NaN transform must stay in the table while it is invalid")

	engine := miscPerShard(h, func(q physics.Query) miscEngineBody { return miscReadBody(q, a) })
	for shard, got := range engine {
		require.False(t, got.Exists, "shard %d: A has no body while its transform is NaN", shard)
		require.Contains(t, got.Rejected, "transform.position", "shard %d", shard)
	}

	cardinaltest.Set(h.w, a, physics.Transform2D{})
	h.tick()

	got := miscEngineBodyOf(h, a)
	require.True(t, got.Exists, "A is simulated again once its transform is repaired")
	require.Empty(t, got.Rejected)

	tr := h.transform(a)
	require.False(t, math.IsNaN(tr.Position.X), "A's transform should be finite after the repair")
	require.Less(t, tr.Position.Y, 0.0, "A falls from the repaired pose")
}

// TestReconcileFailureClearedByRepairAndRebuild covers the life of a rejection around rebuilds:
// a repair takes effect whether or not the world is dropped in between, and a rebuild leaves out
// an entity that is still invalid.
func TestReconcileFailureClearedByRepairAndRebuild(t *testing.T) {
	t.Parallel()

	h := newWorld(t)
	a := h.spawn("a", 0, 0, reconcileBoxBody())
	h.tick()

	requireRejected := func(phase string) {
		t.Helper()

		got := miscEngineBodyOf(h, a)
		require.False(t, got.Exists, "%s: A should have no body", phase)
		require.NotEmpty(t, got.Rejected, "%s: A should be rejected", phase)
	}

	requireFalling := func(phase string) {
		t.Helper()

		before := h.pos(a).Y
		h.tick()

		got := miscEngineBodyOf(h, a)
		require.True(t, got.Exists, "%s: A should have a body", phase)
		require.Empty(t, got.Rejected, "%s: A should not be rejected", phase)
		require.Less(t, h.pos(a).Y, before, "%s: the write-back should resume (A falls under gravity)", phase)
	}

	cardinaltest.Set(h.w, a, physics.NewPhysicsBody2D(physics.BodyTypeDynamic))
	h.tick()
	requireRejected("after the first failure")

	// Repaired, and the world dropped before the next step: the rebuild builds A.
	cardinaltest.Set(h.w, a, reconcileBoxBody())
	h.invalidate()
	requireFalling("after a repair and a rebuild")

	cardinaltest.Set(h.w, a, physics.NewPhysicsBody2D(physics.BodyTypeDynamic))
	h.tick()
	requireRejected("after the second failure")

	// Still invalid when the world is dropped: the rebuild leaves A out and writes nothing.
	frozen := miscMotionBits(h, a)

	h.invalidate()
	h.tickN(2)
	requireRejected("after a rebuild with A still invalid")
	require.Equal(t, frozen, miscMotionBits(h, a), "a rebuild does not write the rows of an invalid entity")

	cardinaltest.Set(h.w, a, reconcileBoxBody())
	requireFalling("after a rebuild and then a repair")
}

// TestManualTransitionAlwaysZeroesBox2DVelocity verifies that a moving body switched to Manual or
// Static has no velocity in Box2D from then on, whatever its Velocity2D says, in the live world
// and in a rebuilt one.
func TestManualTransitionAlwaysZeroesBox2DVelocity(t *testing.T) {
	t.Parallel()

	for _, target := range []physics.BodyType{physics.BodyTypeManual, physics.BodyTypeStatic} {
		t.Run(miscKindName(target), func(t *testing.T) {
			t.Parallel()

			moving := physics.Velocity2D{Linear: vec(5, 0), Angular: 2}

			h := newWorld(t, withZeroGravity())
			id := h.spawnFull("body", physics.Transform2D{Position: vec(1, 0)}, moving, reconcileBoxBody())
			h.tick()

			got := miscEngineBodyOf(h, id)
			require.Equal(t, moving.Linear, got.Linear, "Box2D holds the dynamic body's velocity")
			require.InDelta(t, moving.Angular, got.Angular, 1e-12)

			h.editBody(id, func(pb *physics.PhysicsBody2D) { pb.BodyType = target })

			poseBefore := h.transform(id)

			requireStill := func(phase string) {
				t.Helper()

				still := miscEngineBodyOf(h, id)
				require.True(t, still.Exists, phase)
				assert.Equal(t, physics.Vec2{}, still.Linear, "%s: Box2D holds no linear velocity", phase)
				assert.Zero(t, still.Angular, "%s: Box2D holds no angular velocity", phase)
				requireXY(t, phase+": the body stays where it was",
					still.Position, poseBefore.Position.X, poseBefore.Position.Y)
				assert.Equal(t, poseBefore, h.transform(id), "%s: the step does not write the pose", phase)
				assert.Equal(t, moving, h.velocity(id), "%s: the step does not write the velocity", phase)
			}

			h.tick()
			requireStill("the tick of the switch")

			h.tickN(10)
			requireStill("ten ticks later")

			h.invalidate()
			h.tickN(10)
			requireStill("after a rebuild")
		})
	}
}

// TestManualAndStaticTransitionRestoreDriftedPose verifies that a body that becomes Manual or
// Static stands exactly where its Transform2D says, whatever Box2D held for it before: a body
// that drifted and was then out of the simulation for a while, and a body that is still falling
// when the game pins it. Either way it stays there.
func TestManualAndStaticTransitionRestoreDriftedPose(t *testing.T) {
	t.Parallel()

	start := physics.Transform2D{Position: vec(0, 10), Rotation: 0.25}

	cases := []struct {
		name          string
		target        physics.BodyType
		invalidWindow bool
	}{
		{"Manual", physics.BodyTypeManual, true},
		{"Static", physics.BodyTypeStatic, true},
		{"Manual_live", physics.BodyTypeManual, false},
		{"Static_live", physics.BodyTypeStatic, false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			h := newWorld(t)
			id := h.spawnFull("body", start, physics.Velocity2D{Angular: 3}, reconcileBoxBody())

			// Let position and rotation drift away from the start pose.
			h.tickN(10)
			require.Less(t, h.pos(id).Y, 9.9, "the body should fall away from its start pose")
			require.Greater(t, h.rot(id), start.Rotation+0.1, "the body should turn away from its start pose")

			if tc.invalidWindow {
				h.editBody(id, func(pb *physics.PhysicsBody2D) { pb.LinearDamping = -1 })
				h.tickN(10)
				require.False(t, miscEngineBodyOf(h, id).Exists, "no body while the damping is negative")
			}

			// Repair, switch the type and put the start pose back, in one edit.
			cardinaltest.Set(h.w, id, start)
			cardinaltest.Set(h.w, id, physics.NewPhysicsBody2D(tc.target, miscUnitBox()))
			h.tick()

			requirePinned := func(phase string) {
				t.Helper()

				got := miscEngineBodyOf(h, id)
				require.True(t, got.Exists, phase)
				require.Equal(t, start.Position, got.Position, "%s: Box2D holds the Transform2D's position", phase)
				require.InDelta(t, start.Rotation, got.Angle, 1e-15,
					"%s: Box2D holds the Transform2D's rotation", phase)
				require.Equal(t, start, h.transform(id), "%s: the step does not write the pose", phase)
			}

			requirePinned("the pose snapped to the Transform2D")

			h.tickN(10)
			requirePinned("the pose stays pinned after stepping")
		})
	}
}

// shapeDiffProps is what Box2D holds for one shape of a body.
type shapeDiffProps struct {
	Friction    float64
	Restitution float64
	Density     float64
	Category    uint64
	Mask        uint64
	Group       int
	Sensor      bool
}

// shapeDiffRead reads every Box2D shape of an entity's body, in Box2D's order. A chain shows up
// as one shape per segment.
func shapeDiffRead(h *worldHelper, id cardinal.Entity) []shapeDiffProps {
	h.t.Helper()

	return queryBoth(h, func(q physics.Query) []shapeDiffProps {
		w := physics.WorldOf(q)

		bodyID, ok := physics.BodyOf(q, id)
		if w == nil || !ok {
			return nil
		}

		ids := make([]box2d.ShapeID, w.BodyShapeCount(bodyID))
		ids = ids[:w.BodyShapes(bodyID, ids)]

		out := make([]shapeDiffProps, 0, len(ids))
		for _, shapeID := range ids {
			filter := w.ShapeFilter(shapeID)
			out = append(out, shapeDiffProps{
				Friction:    w.ShapeFriction(shapeID),
				Restitution: w.ShapeRestitution(shapeID),
				Density:     w.ShapeDensity(shapeID),
				Category:    filter.CategoryBits,
				Mask:        filter.MaskBits,
				Group:       filter.GroupIndex,
				Sensor:      w.IsShapeSensor(shapeID),
			})
		}

		return out
	})
}

// shapeDiffStillValid reports, per shard, whether each of the given shape ids still names a shape.
func shapeDiffStillValid(h *worldHelper, ids [][]box2d.ShapeID) [][]bool {
	h.t.Helper()

	shard := 0

	return miscPerShard(h, func(q physics.Query) []bool {
		w := physics.WorldOf(q)

		out := make([]bool, len(ids[shard]))
		for i, shapeID := range ids[shard] {
			out[i] = w.IsShapeValid(shapeID)
		}

		shard++

		return out
	})
}

// TestClassifyShapeDiff pins how an edit of the shape list reaches Box2D, by what can be seen of
// it: an unchanged list touches nothing (the sleeping body stays asleep), a change of friction,
// restitution, density or filter is set on the existing shape, and any other change replaces the
// body's shapes.
func TestClassifyShapeDiff(t *testing.T) {
	t.Parallel()

	// setup returns a world with one sleeping unit box in it and the box's shape ids per shard.
	setup := func(t *testing.T) (*worldHelper, cardinal.Entity, [][]box2d.ShapeID) {
		t.Helper()

		h := newWorld(t, withZeroGravity())
		id := h.spawn("box", 0, 0, reconcileBoxBody())
		h.tick()

		h.editBody(id, func(pb *physics.PhysicsBody2D) { pb.Awake = false })
		h.tick()
		require.False(t, miscEngineBodyOf(h, id).Awake, "the box sleeps when asked to")
		require.False(t, h.body(id).Awake)

		before := miscShapeIDs(h, id)
		for shard := range before {
			require.Len(t, before[shard], 1, "shard %d", shard)
		}

		return h, id, before
	}

	requireUntouched := func(t *testing.T, h *worldHelper, id cardinal.Entity, before [][]box2d.ShapeID) {
		t.Helper()

		assert.Equal(t, before, miscShapeIDs(h, id), "the shapes are the ones the body had")
		assert.False(t, miscEngineBodyOf(h, id).Awake, "writing the value a row already holds disturbs nothing")
	}

	t.Run("shared storage fast path", func(t *testing.T) {
		t.Parallel()

		h, id, before := setup(t)

		cardinaltest.Set(h.w, id, h.body(id))
		h.tick()
		requireUntouched(t, h, id, before)
	})

	t.Run("distinct equal copy", func(t *testing.T) {
		t.Parallel()

		h, id, before := setup(t)

		h.editBody(id, func(pb *physics.PhysicsBody2D) { pb.Shapes = cardinal.ListOf(miscUnitBox()) })
		h.tick()
		requireUntouched(t, h, id, before)
	})

	t.Run("mutable-only change", func(t *testing.T) {
		t.Parallel()

		h, id, before := setup(t)

		h.editShape0(id, func(sh *physics.ColliderShape) {
			sh.Friction = 0.9
			sh.Restitution = 0.5
			sh.CategoryBits = 4
		})
		h.tick()

		assert.Equal(t, before, miscShapeIDs(h, id), "a material change keeps the shape")
		assert.Equal(t, []shapeDiffProps{{
			Friction: 0.9, Restitution: 0.5, Density: 1, Category: 4, Mask: maskAll,
		}}, shapeDiffRead(h, id), "the shape carries the new material and filter")
	})

	t.Run("density change", func(t *testing.T) {
		t.Parallel()

		h, id, before := setup(t)
		require.InDelta(t, 1.0, miscEngineBodyOf(h, id).Mass, 1e-12, "a unit box of density 1")

		h.editShape0(id, func(sh *physics.ColliderShape) { sh.Density = 3 })
		h.tick()

		assert.Equal(t, before, miscShapeIDs(h, id), "a density change keeps the shape")
		assert.InDelta(t, 3.0, miscEngineBodyOf(h, id).Mass, 1e-12, "the body's mass follows the density")
	})

	t.Run("structural geometry change", func(t *testing.T) {
		t.Parallel()

		h, id, before := setup(t)
		require.Empty(t, h.overlapAABB(1.1, -0.1, 1.3, 0.1, nil), "the unit box does not reach x=1.2")

		h.editShape0(id, func(sh *physics.ColliderShape) { sh.HalfExtents = vec(1.5, 0.5) })
		h.tick()

		after := miscShapeIDs(h, id)
		for shard := range before {
			require.Len(t, after[shard], 1, "shard %d", shard)
			assert.NotEqual(t, before[shard][0], after[shard][0], "shard %d: a new geometry is a new shape", shard)
		}

		assert.Equal(t, [][]bool{{false}, {false}}, shapeDiffStillValid(h, before), "the old shape is gone")
		assert.Equal(t, []physics.OverlapHit{{Entity: id, Shape: 0}}, h.overlapAABB(1.1, -0.1, 1.3, 0.1, nil),
			"the wider box reaches x=1.2")
	})

	t.Run("sensor flag change", func(t *testing.T) {
		t.Parallel()

		h, id, before := setup(t)

		h.editShape0(id, func(sh *physics.ColliderShape) { sh.IsSensor = true })
		h.tick()

		assert.Equal(t, [][]bool{{false}, {false}}, shapeDiffStillValid(h, before), "the solid shape is gone")

		props := shapeDiffRead(h, id)
		require.Len(t, props, 1)
		assert.True(t, props[0].Sensor, "the new shape is a sensor")
	})

	t.Run("length change", func(t *testing.T) {
		t.Parallel()

		h, id, before := setup(t)

		h.editBody(id, func(pb *physics.PhysicsBody2D) { pb.Shapes = cardinal.ListOf(miscUnitBox(), miscUnitBox()) })
		h.tick()

		after := miscShapeIDs(h, id)
		for shard := range before {
			require.Len(t, after[shard], 2, "shard %d: one shape id per collider slot", shard)
		}

		assert.Equal(t, [][]bool{{false}, {false}}, shapeDiffStillValid(h, before),
			"a list of another length replaces every shape")
		assert.Equal(t, 2, miscEngineBodyOf(h, id).ShapeCount)
	})

	// A chain's material is given per segment when Box2D builds it, so a change of it rebuilds
	// the chain. The old runtime ignored such a change until the next rebuild.
	t.Run("chain material change", func(t *testing.T) {
		t.Parallel()

		h := newWorld(t, withZeroGravity())
		id := h.spawn("chain", 0, 0, body(physics.BodyTypeStatic,
			withFilter(sampleShape(physics.ShapeTypeStaticChain), 1, maskAll, 0)))
		h.tick()

		segments := shapeDiffRead(h, id)
		require.NotEmpty(t, segments, "a chain is built as segment shapes")

		for _, seg := range segments {
			require.InDelta(t, defaultFriction, seg.Friction, 1e-12)
			require.EqualValues(t, 1, seg.Category)
		}

		h.editShape0(id, func(sh *physics.ColliderShape) {
			sh.Friction = 0.9
			sh.Restitution = 0.25
			sh.CategoryBits = 4
		})
		h.tick()

		rebuilt := shapeDiffRead(h, id)
		require.Len(t, rebuilt, len(segments), "the chain has the same segments")

		for i, seg := range rebuilt {
			assert.InDelta(t, 0.9, seg.Friction, 1e-12, "segment %d friction", i)
			assert.InDelta(t, 0.25, seg.Restitution, 1e-12, "segment %d restitution", i)
			assert.EqualValues(t, 4, seg.Category, "segment %d category", i)
		}
	})
}

// TestShapeDiffSeesUnusedVertexSlots pins that the sync notices an edit of a vertex slot the shape
// does not use. Validate reads every slot of every shape, so such an edit can turn a valid entity
// into an invalid one and back; a sync that compares the used slots only would keep simulating the
// first and never look at the second again. The body is static, so no write-back changes its rows
// and the vertex slot is the only thing that differs.
func TestShapeDiffSeesUnusedVertexSlots(t *testing.T) {
	t.Parallel()

	const slot = physics.MaxPolygonVertices - 1

	wantErr := fmt.Sprintf("vertices[%d]", slot)

	poisoned := circle(0.5)
	poisoned.Vertices[slot] = vec(math.NaN(), 0)

	require.NoError(t, circle(0.5).Validate())
	require.ErrorContains(t, poisoned.Validate(), wantErr, "Validate reads the slots a circle does not use")

	t.Run("written", func(t *testing.T) {
		t.Parallel()

		h := newWorld(t, withZeroGravity())
		id := h.spawn("circle", 0, 0, body(physics.BodyTypeStatic, circle(0.5)))
		h.tick()
		require.True(t, miscEngineBodyOf(h, id).Exists)

		h.editShape0(id, func(sh *physics.ColliderShape) { sh.Vertices[slot] = vec(math.NaN(), 0) })
		miscTickNoAbort(h, "stepping after a NaN was written to an unused vertex slot")

		got := miscEngineBodyOf(h, id)
		assert.False(t, got.Exists, "an entity whose components fail Validate has no body")
		assert.Contains(t, got.Rejected, wantErr)
	})

	t.Run("cleared", func(t *testing.T) {
		t.Parallel()

		h := newWorld(t, withZeroGravity())
		id := h.spawn("circle", 0, 0, body(physics.BodyTypeStatic, poisoned))
		miscTickNoAbort(h, "stepping with a NaN in an unused vertex slot")

		got := miscEngineBodyOf(h, id)
		require.False(t, got.Exists, "the entity starts out rejected")
		require.Contains(t, got.Rejected, wantErr)

		h.editShape0(id, func(sh *physics.ColliderShape) { sh.Vertices[slot] = physics.Vec2{} })
		h.tick()

		got = miscEngineBodyOf(h, id)
		assert.True(t, got.Exists, "an entity is simulated again once its components pass Validate")
		assert.Empty(t, got.Rejected)
	})
}

// TestEffectiveBox2DVelocity pins the velocity Box2D holds for a body of each kind, whichever way
// the body got there: spawned into a live world, edited, or rebuilt. A static or manual body has
// none, whatever its Velocity2D says, and a body with FixedRotation does not turn.
func TestEffectiveBox2DVelocity(t *testing.T) {
	t.Parallel()

	withFixedRotation := func(pb physics.PhysicsBody2D) physics.PhysicsBody2D {
		pb.FixedRotation = true

		return pb
	}

	tests := []struct {
		name string
		body physics.PhysicsBody2D
		// keepLinear and keepAngular say which parts of a Velocity2D reach Box2D.
		keepLinear  bool
		keepAngular bool
	}{
		{
			name:       "dynamic preserves linear and angular",
			body:       physics.NewPhysicsBody2D(physics.BodyTypeDynamic, miscUnitBox()),
			keepLinear: true, keepAngular: true,
		},
		{
			name:       "kinematic preserves linear and angular",
			body:       physics.NewPhysicsBody2D(physics.BodyTypeKinematic, miscUnitBox()),
			keepLinear: true, keepAngular: true,
		},
		{
			name:       "fixed rotation zeroes angular only",
			body:       withFixedRotation(physics.NewPhysicsBody2D(physics.BodyTypeDynamic, miscUnitBox())),
			keepLinear: true, keepAngular: false,
		},
		{
			name: "static zeroes both",
			body: physics.NewPhysicsBody2D(physics.BodyTypeStatic, miscUnitBox()),
		},
		{
			name: "manual zeroes both",
			body: physics.NewPhysicsBody2D(physics.BodyTypeManual, miscUnitBox()),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			requireEffective := func(h *worldHelper, id cardinal.Entity, vel physics.Velocity2D, phase string) {
				t.Helper()

				wantLin, wantAng := physics.Vec2{}, 0.0
				if tt.keepLinear {
					wantLin = vel.Linear
				}

				if tt.keepAngular {
					wantAng = vel.Angular
				}

				got := miscEngineBodyOf(h, id)
				require.True(t, got.Exists, phase)
				assert.Equal(t, wantLin, got.Linear, "%s: linear velocity in Box2D", phase)
				assert.InDelta(t, wantAng, got.Angular, 1e-9, "%s: angular velocity in Box2D", phase)
			}

			vel := physics.Velocity2D{Linear: vec(3, -4), Angular: 1.5}

			// Nothing here changes a velocity: no gravity, no damping, nothing to hit.
			h := newWorld(t, withZeroGravity())
			h.tick()

			id := h.spawnFull("body", physics.Transform2D{}, vel, tt.body)
			h.tick()
			requireEffective(h, id, vel, "spawned into a live world")

			edited := physics.Velocity2D{Linear: vec(-2, 1), Angular: 0.5}
			cardinaltest.Set(h.w, id, edited)
			h.tick()
			requireEffective(h, id, edited, "after a Velocity2D edit")

			h.invalidate()
			h.tick()
			requireEffective(h, id, edited, "after a rebuild")

			if !tt.keepLinear {
				assert.Equal(t, edited, h.velocity(id),
					"the step leaves the Velocity2D of a body it does not move alone")
			}
		})
	}
}
