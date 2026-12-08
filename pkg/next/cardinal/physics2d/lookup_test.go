package physics2d_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/pkg/box2d"
	"github.com/argus-labs/world-engine/pkg/next/cardinal"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/cardinaltest"
	physics "github.com/argus-labs/world-engine/pkg/next/cardinal/physics2d"
)

// lookupSpawnTwoShapeBody spawns one static entity with two collider slots: a box in slot 0 and
// a circle in slot 1.
func lookupSpawnTwoShapeBody(h *worldHelper) cardinal.Entity {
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
	owner      cardinal.Entity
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

func lookupRead(q physics.Query, id cardinal.Entity) lookupView {
	var view lookupView

	w := physics.WorldOf(q)
	view.world = w != nil

	bodyID, hasBody := physics.BodyOf(q, id)
	view.hasBody = hasBody
	view.shapes, view.hasShapes = physics.ShapesOf(q, id)

	if w == nil || !hasBody {
		return view
	}

	view.owner = cardinal.Entity(w.BodyUserData(bodyID))
	view.shapeCount = w.BodyShapeCount(bodyID)

	for _, shapeID := range view.shapes {
		view.slots = append(view.slots, lookupSlot{
			onBody:   w.ShapeBody(shapeID) == bodyID,
			userData: w.ShapeUserData(shapeID),
		})
	}

	return view
}

func lookupViews(h *worldHelper, id cardinal.Entity) []lookupView {
	h.t.Helper()

	return miscPerShard(h, func(q physics.Query) lookupView { return lookupRead(q, id) })
}

// requireNoLookup requires that neither shard resolves the entity to a body or to shapes.
func requireNoLookup(t *testing.T, h *worldHelper, id cardinal.Entity, why string) {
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

// TestLookup_UnknownAndDestroyedEntity checks that the module resolves nothing for an entity it
// does not simulate: one that never existed, one without the components, one that lost a
// component, and one that was destroyed.
func TestLookup_UnknownAndDestroyedEntity(t *testing.T) {
	t.Parallel()

	h := newWorld(t, withZeroGravity())
	id := lookupSpawnTwoShapeBody(h)
	bare := h.w.Spawn(cardinal.HostIdentity, probe{Label: "bare"})
	h.tickN(3)

	// An index no test spawns up to, with a live-looking generation.
	unknown := cardinal.Entity(999_999<<32 | 1)
	require.False(t, h.alive(unknown))
	requireNoLookup(t, h, unknown, "an entity that never existed")
	requireNoLookup(t, h, bare, "an entity with no physics components")

	// Losing one of the three components takes the body away; getting it back returns it.
	cardinaltest.Delete[physics.Velocity2D](h.w, id)
	h.tick()
	requireNoLookup(t, h, id, "an entity without a Velocity2D")
	assert.Equal(t, [2]int{0, 0}, miscTracked(h), "the record of an entity that lost a component is dropped")

	cardinaltest.Set(h.w, id, physics.Velocity2D{})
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

// TestLookup_EngineNilBeforeInitAndAfterReset pins the lifetime of the Box2D world: there is none
// before the first step, and none from an invalidation until the next step or query builds one.
func TestLookup_EngineNilBeforeInitAndAfterReset(t *testing.T) {
	t.Parallel()

	t.Run("rebuilt_by_tick", func(t *testing.T) {
		t.Parallel()

		h := newWorld(t, withZeroGravity())
		id := lookupSpawnTwoShapeBody(h)

		require.False(t, miscWorldBuilt(h), "no world before the first step")
		requireNoLookup(t, h, id, "before the first step")

		h.tickN(3)
		require.True(t, miscWorldBuilt(h))

		h.invalidate()
		require.False(t, miscWorldBuilt(h), "no world after an invalidation")
		requireNoLookup(t, h, id, "after an invalidation")
		assert.Equal(t, [2]int{0, 0}, miscTracked(h), "an invalidation forgets every record")

		h.tick()
		require.True(t, miscWorldBuilt(h), "the next step builds a world")

		for shard, view := range lookupViews(h, id) {
			require.True(t, view.hasBody, "shard %d: the rebuilt world has the entity's body", shard)
			assert.Equal(t, id, view.owner, "shard %d", shard)
			assert.Len(t, view.shapes, 2, "shard %d", shard)
		}
	})

	t.Run("rebuilt_by_query", func(t *testing.T) {
		t.Parallel()

		h := newWorld(t, withZeroGravity())
		id := lookupSpawnTwoShapeBody(h)
		h.tickN(3)

		h.invalidate()
		require.False(t, miscWorldBuilt(h), "no world after an invalidation")

		// A ray that crosses the box builds the world it is cast into.
		hit := h.raycast(1, 5, 1, -5, nil)
		require.True(t, hit.Hit, "a query after an invalidation sees the tables")
		assert.Equal(t, id, hit.Entity)
		require.True(t, miscWorldBuilt(h), "the query built a world")

		built := miscPerShard(h, physics.WorldOf)

		for shard, view := range lookupViews(h, id) {
			require.True(t, view.hasBody, "shard %d: the query-built world has the entity's body", shard)
			assert.Len(t, view.shapes, 2, "shard %d", shard)
		}

		// The step that follows steps that world: it does not build a second one.
		h.tick()

		stepped := miscPerShard(h, physics.WorldOf)
		for shard := range built {
			assert.Same(t, built[shard], stepped[shard], "shard %d: the step kept the query-built world", shard)
		}
	})
}
