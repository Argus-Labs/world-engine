package physics2d_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/pkg/next/cardinal/cardinaltest"
	physics "github.com/argus-labs/world-engine/pkg/next/cardinal/physics2d"
)

// TestCompoundPerShapeSensorFilterInOverlapAABB verifies that OverlapAABB applies IncludeSensors
// per shape on a compound body: the solid shape is always returned, the sensor shape only when
// IncludeSensors is set.
func TestCompoundPerShapeSensorFilterInOverlapAABB(t *testing.T) {
	t.Parallel()

	h := newWorld(t, withZeroGravity())

	solid := withFilter(atOffset(box(0.5, 0.5), -1, 0), 1, maskAll, 0)
	sensor := withFilter(asSensor(atOffset(box(0.5, 0.5), 1, 0)), 1, maskAll, 0)
	sensor.Density = 0

	pb := body(physics.BodyTypeStatic, solid, sensor)
	pb.GravityScale = 0

	compound := h.spawn("compound", 0, 0, pb)
	h.tick()

	solidOnly := []physics.OverlapHit{{Entity: compound, Shape: 0}}

	withoutSensors := h.overlapAABB(-2, -1, 2, 1,
		&physics.QueryFilter{CategoryBits: catAll, MaskBits: maskAll, IncludeSensors: false})
	require.Equal(t, solidOnly, withoutSensors)

	assert.Equal(t, solidOnly, h.overlapAABB(-2, -1, 2, 1, nil), "no filter means every solid shape")

	// The result is ordered by entity and then by shape index, so the two shapes compare in order.
	withSensors := h.overlapAABB(-2, -1, 2, 1,
		&physics.QueryFilter{CategoryBits: catAll, MaskBits: maskAll, IncludeSensors: true})
	assert.Equal(t, []physics.OverlapHit{
		{Entity: compound, Shape: 0},
		{Entity: compound, Shape: 1},
	}, withSensors)
}

// TestStaticBodyTransformEditReflectedByRaycast verifies that moving a static body's Transform2D
// moves its Box2D shapes at the next step: until then a query still sees the world of the last
// step, and from then on a ray misses the old place and hits the new one.
func TestStaticBodyTransformEditReflectedByRaycast(t *testing.T) {
	t.Parallel()

	h := newWorld(t, withZeroGravity())
	wall := h.spawn("wall", 5, 0, body(physics.BodyTypeStatic, withFilter(box(0.5, 2), 0xFFFF, 0xFFFF, 0)))
	h.tick()

	hitAtOld := h.raycast(0, 0, 10, 0, nil)
	require.True(t, hitAtOld.Hit)
	assert.Equal(t, wall, hitAtOld.Entity)

	h.setPos(wall, 5, 10)

	stale := h.raycast(0, 0, 10, 0, nil)
	require.True(t, stale.Hit, "a query sees the world as the last step left it")
	assert.Equal(t, wall, stale.Entity)

	h.tick()

	missAtOld := h.raycast(0, 0, 10, 0, nil)
	assert.False(t, missAtOld.Hit, "a ray at the old position must miss once the step has moved the static body")

	hitAtNew := h.raycast(0, 10, 10, 10, nil)
	require.True(t, hitAtNew.Hit, "a ray at the new position must hit the moved static body")
	assert.Equal(t, wall, hitAtNew.Entity)
	assert.InDelta(t, 4.5, hitAtNew.Point.X, 1e-9, "the ray stops at the wall's near face")
}

// TestMutateComponentsThenInvalidate verifies that component edits and an invalidation of the
// Box2D world can land between the same two ticks: the next step builds a world from the edited
// tables and steps it once, in that tick.
func TestMutateComponentsThenInvalidate(t *testing.T) {
	t.Parallel()

	const (
		gravity  = -9.8
		subSteps = 4
	)

	h := newWorld(t, withGravity(0, gravity))
	ball := h.spawn("ball", 0, 10, body(physics.BodyTypeDynamic, withFilter(circle(0.5), 0xFFFF, 0xFFFF, 0)))
	h.tickN(5)
	require.Less(t, h.pos(ball).Y, 10.0, "the ball is falling before the edit")

	cardinaltest.Set(h.w, ball, physics.Transform2D{Position: vec(3, 20)})
	cardinaltest.Set(h.w, ball, physics.Velocity2D{})
	h.invalidate()
	require.False(t, miscWorldBuilt(h), "an invalidation drops the Box2D world")

	h.tick()
	require.True(t, miscWorldBuilt(h), "the next step builds a world from the tables")

	got := miscEngineBodyOf(h, ball)
	require.True(t, got.Exists)

	// One step from rest: each of the sub-steps adds g*dt to the velocity and then moves by it.
	dt := 1.0 / (tickRate * subSteps)
	wantY := 20 + gravity*dt*dt*(1+2+3+4)

	assert.InDelta(t, 3.0, got.Position.X, 1e-12)
	assert.InDelta(t, wantY, got.Position.Y, 1e-9, "the tick that rebuilds the world also steps it, once")
	assert.Equal(t, got.Position, h.pos(ball), "the step wrote the new pose back to the table")

	h.tick()
	assert.Less(t, miscEngineBodyOf(h, ball).Position.Y, wantY, "later ticks keep stepping under gravity")
}
