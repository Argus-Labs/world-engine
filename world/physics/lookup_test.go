package physics_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/pkg/box2d"
	"github.com/argus-labs/world-engine/world"
	"github.com/argus-labs/world-engine/world/physics"
)

// lookupSpawnTwoShapeBody spawns one static entity with two collider slots: a box in slot 0 and
// a circle in slot 1.
func lookupSpawnTwoShapeBody(h *worldHelper) world.Entity {
	h.t.Helper()

	return h.spawn("lookup", 1, 2, body(physics.BodyTypeStatic,
		withFilter(box(0.5, 0.5), 0xFFFF, 0xFFFF, 0),
		withFilter(atOffset(circle(0.25), 1, 0), 0xFFFF, 0xFFFF, 0),
	))
}

// lookupView is what one shard's module resolves an entity to.
type lookupView struct {
	world      bool
	hasBody    bool
	owner      world.Entity
	shapeCount int
	hasShapes  bool
	shapes     []box2d.ShapeID
	slots      []lookupSlot
}

// lookupSlot is one collider slot of a lookupView: whether its Box2D shape sits on the entity's
// body, and the slot index the shape carries as user data.
type lookupSlot struct {
	onBody   bool
	userData uint64
}

func lookupRead(q *physics.Space, id world.Entity) lookupView {
	var view lookupView

	w := physics.WorldOf(q)
	view.world = w != nil

	bodyID, hasBody := physics.BodyOf(q, id)
	view.hasBody = hasBody
	view.shapes, view.hasShapes = physics.ShapesOf(q, id)

	if w == nil || !hasBody {
		return view
	}

	view.owner = world.Entity(w.BodyUserData(bodyID))
	view.shapeCount = w.BodyShapeCount(bodyID)

	for _, shapeID := range view.shapes {
		view.slots = append(view.slots, lookupSlot{
			onBody:   w.ShapeBody(shapeID) == bodyID,
			userData: w.ShapeUserData(shapeID),
		})
	}

	return view
}

func lookupViews(h *worldHelper, id world.Entity) []lookupView {
	h.t.Helper()

	return miscPerShard(h, func(q *physics.Space) lookupView { return lookupRead(q, id) })
}

// requireNoLookup requires that neither shard resolves the entity to a body or to shapes.
func requireNoLookup(t *testing.T, h *worldHelper, id world.Entity, why string) {
	t.Helper()

	for shard, view := range lookupViews(h, id) {
		require.False(t, view.hasBody, "shard %d: %s: no body", shard, why)
		require.False(t, view.hasShapes, "shard %d: %s: no shapes", shard, why)
		require.Nil(t, view.shapes, "shard %d: %s: no shape ids", shard, why)
	}
}

// TestLookup_BodyAndShapeIDsForSpawnedEntity checks that an entity resolves to the Box2D objects
// the step built for it: the body carries the entity as user data and each shape its slot index.
func TestLookup_BodyAndShapeIDsForSpawnedEntity(t *testing.T) {
	t.Parallel()

	h := newWorld(t, withZeroGravity())
	id := lookupSpawnTwoShapeBody(h)
	h.tickN(3)

	for shard, view := range lookupViews(h, id) {
		require.True(t, view.world, "shard %d: the world exists after a step", shard)
		require.True(t, view.hasBody, "shard %d: a spawned entity has a body", shard)
		assert.Equal(t, id, view.owner, "shard %d: the body's user data is the entity", shard)
		assert.Equal(t, 2, view.shapeCount, "shard %d", shard)

		require.True(t, view.hasShapes, "shard %d: a spawned entity has shape ids", shard)
		require.Len(t, view.slots, 2, "shard %d: one shape id per collider slot", shard)

		for slot, got := range view.slots {
			assert.True(t, got.onBody, "shard %d: slot %d belongs to the entity's body", shard, slot)
			assert.EqualValues(t, slot, got.userData, "shard %d: slot %d carries its index as user data", shard, slot)
		}
	}

	assert.Equal(t, [2]int{1, 1}, miscTracked(h), "one record, and it has a body")
}

// TestLookup_UnknownAndDestroyedEntity checks that the space resolves nothing for an entity it
// does not simulate: one that never existed, one without the components, one that lost a
// component, and one that was destroyed.
func TestLookup_UnknownAndDestroyedEntity(t *testing.T) {
	t.Parallel()

	h := newWorld(t, withZeroGravity())
	id := lookupSpawnTwoShapeBody(h)

	var bare world.Entity

	h.do(func(ctx *world.Context) { bare = ctx.Entities.Spawn(world.HostIdentity) })
	h.tickN(3)

	// An index no test spawns up to, with a live-looking generation.
	unknown := world.Entity(999_999<<32 | 1)
	require.False(t, h.alive(unknown))
	requireNoLookup(t, h, unknown, "an entity that never existed")
	requireNoLookup(t, h, bare, "an entity with no physics components")

	// Losing one of the three components takes the body away; getting it back returns it.
	h.do(func(*world.Context) { h.space().Velocities.Delete(id) })
	h.tick()
	requireNoLookup(t, h, id, "an entity without a Velocity2D")
	assert.Equal(t, [2]int{0, 0}, miscTracked(h), "the record of an entity that lost a component is dropped")

	hset(h, id, physics.Velocity2D{})
	h.tick()

	for shard, view := range lookupViews(h, id) {
		require.True(t, view.hasBody, "shard %d: the body is back with the component", shard)
		require.Len(t, view.shapes, 2, "shard %d", shard)
	}

	require.True(t, h.destroy(id), "destroy the lookup entity")
	h.tickN(2)
	requireNoLookup(t, h, id, "a destroyed entity")
	assert.Equal(t, [2]int{0, 0}, miscTracked(h), "nothing is tracked once the only body is gone")
}

// TestLookup_WorldLifecycle checks when the space holds a Box2D world: not before the first step,
// a new one built by a restore with the entity's body in it, and none after a reset until the
// next step.
func TestLookup_WorldLifecycle(t *testing.T) {
	t.Parallel()

	h := newWorld(t, withZeroGravity())
	id := lookupSpawnTwoShapeBody(h)

	require.False(t, miscWorldBuilt(h), "no world before the first step")
	requireNoLookup(t, h, id, "before the first step")
	assert.False(t, h.raycast(1, 5, 1, -5, nil).Hit, "a query before the first step sees nothing")

	h.tickN(3)
	require.True(t, miscWorldBuilt(h))

	h.restore()
	require.True(t, miscWorldBuilt(h), "a restore builds a world")

	for shard, view := range lookupViews(h, id) {
		require.True(t, view.hasBody, "shard %d: the restored world has the entity's body", shard)
		assert.Equal(t, id, view.owner, "shard %d", shard)
		assert.Len(t, view.shapes, 2, "shard %d", shard)
	}

	hit := h.raycast(1, 5, 1, -5, nil)
	require.True(t, hit.Hit, "a query after a restore sees the tables")
	assert.Equal(t, id, hit.Entity)

	built := physics.WorldOf(h.space())

	h.tick()
	assert.Same(t, built, physics.WorldOf(h.space()), "the step keeps the restored world")

	h.g.before = func(ctx *world.Context) { ctx.Reset() }
	h.g.noStep = true
	h.tick()
	require.False(t, miscWorldBuilt(h), "no world after a reset")
	assert.Equal(t, [2]int{0, 0}, miscTracked(h), "a reset forgets every record")

	h.g.before, h.g.noStep = nil, false
	h.tick()
	require.True(t, miscWorldBuilt(h), "the next step builds a world")
	assert.Equal(t, [2]int{0, 0}, miscTracked(h), "the reset emptied the tables")
}
