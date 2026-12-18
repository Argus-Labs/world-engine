package physics_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/world"
	"github.com/argus-labs/world-engine/world/physics"
)

// The space's registry hooks: OnRestore builds a Box2D world from the tables, OnReset drops it,
// and OnDestroy removes a destroyed entity's body at once.

// TestRestoreDoesNotRefireContactBegin restores, again and again, a scene of touching pairs: a
// sleeping stack, a ball resting on the floor and a ball floating in a sensor. ActiveContacts is
// in the snapshot, so a restored space knows which pairs were touching: none begins again, none
// ends, and the pairs listed are the same.
func TestRestoreDoesNotRefireContactBegin(t *testing.T) {
	t.Parallel()

	h := newWorld(t)
	plank, boxes := buildSleepingStack(t, h, 3)

	gate := h.spawn("gate", 8, 5, body(physics.BodyTypeStatic, asSensor(box(2, 2))))
	floater := h.spawn("floater", 8, 5, zeroG(circle(0.5)))
	h.tickN(5)

	movers := append([]world.Entity{plank, floater}, boxes...)
	untilAsleep(t, h, movers)

	pairs := h.activePairs()
	require.True(t, scenarioHasPair(pairs, plank, boxes[0]))
	require.True(t, scenarioHasPair(pairs, floater, gate))

	settled := len(h.events)

	for range 3 {
		h.restore()
		h.tick()

		for _, e := range movers {
			assert.True(t, h.body(e).Awake, "%s: a restore wakes every body", h.label(e))
		}

		untilAsleep(t, h, movers)
	}

	assert.Len(t, h.events, settled, "no contact begins or ends through three restores")
	assert.Equal(t, pairs, h.activePairs(), "the same pairs are touching")

	// Parting a pair after a restore ends it once.
	h.setPos(floater, 30, 30)
	h.tick()
	assert.Equal(t, 1, h.countBetween(triggerEnd, floater, gate))
	assert.Equal(t, 1, h.countBetween(triggerBegin, floater, gate))
}

// TestRestoreContinuesStepping restores a world in the middle of a fall: the restored world goes
// on from the tables and computes what the world that was never restored computes. A body that
// touches nothing has no state in Box2D beyond its pose and velocity, so the two agree to within
// the rounding of a rotation rebuilt from its angle.
func TestRestoreContinuesStepping(t *testing.T) {
	t.Parallel()

	for _, workers := range []int{0, 4} {
		kept := newWorld(t, withWorkers(workers))
		restored := newWorld(t, withWorkers(workers))

		var ids [2][]world.Entity

		for i, h := range []*worldHelper{kept, restored} {
			h.spawn("floor", 0, -1, ground(20))
			ids[i] = append(ids[i],
				h.spawnSpinning("ball", 0, 10, 3, body(physics.BodyTypeDynamic, circle(0.5))),
				h.spawnMoving("cart", -5, 3, 1, 0, body(physics.BodyTypeKinematic, box(0.5, 0.5))),
			)
			h.tickN(20)
		}

		restored.restore()

		for range 30 {
			kept.tick()
			restored.tick()

			for j := range ids[0] {
				a, b := kept.transform(ids[0][j]), restored.transform(ids[1][j])
				va, vb := kept.velocity(ids[0][j]), restored.velocity(ids[1][j])
				label := kept.label(ids[0][j])

				assert.InDelta(t, a.Position.X, b.Position.X, 1e-9, "workers=%d %s", workers, label)
				assert.InDelta(t, a.Position.Y, b.Position.Y, 1e-9, "workers=%d %s", workers, label)
				assert.InDelta(t, a.Rotation, b.Rotation, 1e-9, "workers=%d %s", workers, label)
				assert.InDelta(t, va.Linear.X, vb.Linear.X, 1e-9, "workers=%d %s", workers, label)
				assert.InDelta(t, va.Linear.Y, vb.Linear.Y, 1e-9, "workers=%d %s", workers, label)
				assert.InDelta(t, va.Angular, vb.Angular, 1e-9, "workers=%d %s", workers, label)
			}
		}

		// Then the ball lands on the floor, once.
		restored.tickN(200)
		assert.InDelta(t, 0.5, restored.pos(ids[1][0]).Y, 0.05, "workers=%d: the ball lands", workers)
		assert.Equal(t, 1, restored.countTouching(contactBegin, ids[1][0]), "workers=%d", workers)
	}
}

// TestOnDestroyRemovesTheBodyAtOnce destroys an entity between steps. Its body leaves the Box2D
// world in the Destroy call: a query made before the next step no longer finds it. The next step
// ends its pairs. Destroying a parent removes the bodies of its children too.
func TestOnDestroyRemovesTheBodyAtOnce(t *testing.T) {
	t.Parallel()

	h := newWorld(t)
	floor := h.spawn("floor", 0, groundY, ground(10))
	ball := h.spawn("ball", 0, 0.5, body(physics.BodyTypeDynamic, circle(0.5)))

	var parent, child world.Entity

	h.do(func(ctx *world.Context) {
		parent = ctx.Entities.Spawn(world.HostIdentity)
		child = ctx.Entities.SpawnChild(parent)
		h.space().Attach(parent, physics.Transform2D{Position: vec(5, 0.5)}, physics.Velocity2D{},
			body(physics.BodyTypeDynamic, box(0.5, 0.5)))
		h.space().Attach(child, physics.Transform2D{Position: vec(-5, 0.5)}, physics.Velocity2D{},
			body(physics.BodyTypeDynamic, box(0.5, 0.5)))
	})

	h.tickN(5)
	require.Equal(t, 1, h.countBetween(contactBegin, ball, floor))
	require.Equal(t, [2]int{4, 4}, miscTracked(h))
	require.Equal(t, ball, h.raycast(0, 5, 0, -5, nil).Entity)

	require.True(t, h.destroy(ball))
	assert.Equal(t, [2]int{3, 3}, miscTracked(h), "Destroy removes the record")
	assert.Equal(t, floor, h.raycast(0, 5, 0, -5, nil).Entity, "a query before the next step misses the ball")
	assert.Zero(t, h.countBetween(contactEnd, ball, floor), "the end waits for the step")

	h.tick()
	assert.Equal(t, 1, h.countBetween(contactEnd, ball, floor), "the next step ends the pair")
	assert.False(t, scenarioHasPair(h.activePairs(), ball, floor))

	require.True(t, h.destroy(parent))
	assert.Equal(t, [2]int{1, 1}, miscTracked(h), "destroying a parent removes its child's body too")
	assert.False(t, h.raycast(-5, 5, -5, 0.2, nil).Hit, "the child's body is gone")
	assert.False(t, h.raycast(5, 5, 5, 0.2, nil).Hit, "the parent's body is gone")

	h.tick()
	assert.Equal(t, 1, h.countBetween(contactEnd, parent, floor))
	assert.Equal(t, 1, h.countBetween(contactEnd, child, floor))
	assert.Empty(t, h.activePairs())
}

// TestResetDropsTheWorld resets the run while pairs are touching. The reset wipes the tables and
// ActiveContacts, and OnReset drops the Box2D world: no end is reported for the wiped pairs, and
// what the next run spawns begins its contacts afresh.
func TestResetDropsTheWorld(t *testing.T) {
	t.Parallel()

	h := newWorld(t)
	floor := h.spawn("floor", 0, groundY, ground(10))
	ball := h.spawn("ball", 0, 0.5, body(physics.BodyTypeDynamic, circle(0.5)))
	h.tickN(5)
	require.Len(t, h.activePairs(), 1)

	// The step runs in the reset tick too, before the reset commits.
	h.g.before = func(ctx *world.Context) { ctx.Reset() }
	h.tick()
	h.g.before = nil

	require.Nil(t, physics.WorldOf(h.space()), "OnReset drops the Box2D world")
	assert.Empty(t, h.activePairs(), "the reset clears ActiveContacts")
	assert.Zero(t, h.space().Bodies.Len(), "the reset empties the tables")
	assert.False(t, h.raycast(0, 5, 0, -5, nil).Hit)

	h.tick()
	assert.Zero(t, h.countBetween(contactEnd, ball, floor), "no end for a pair the reset wiped")

	floor2 := h.spawn("floor2", 0, groundY, ground(10))
	ball2 := h.spawn("ball2", 0, 0.5, body(physics.BodyTypeDynamic, circle(0.5)))
	h.tickN(3)
	assert.Equal(t, 1, h.countBetween(contactBegin, ball2, floor2), "the next run begins its own contacts")
	assert.Equal(t, [2]int{2, 2}, miscTracked(h))
}

// TestStepInsideDo steps the space from a World.Do: the step writes the tables like any other
// game code, and its result is returned to the caller.
func TestStepInsideDo(t *testing.T) {
	t.Parallel()

	h := newWorld(t)
	h.g.noStep = true
	floor := h.spawn("floor", 0, groundY, ground(10))
	ball := h.spawn("ball", 0, 0.45, body(physics.BodyTypeDynamic, circle(0.5)))

	var begins []physics.Contact

	h.do(func(ctx *world.Context) {
		c := h.space().Step(ctx)
		begins = append(begins, c.Begin...)
	})

	require.Len(t, begins, 1)
	assert.True(t, begins[0].Involves(ball) && begins[0].Involves(floor))
	assert.True(t, begins[0].HasPoint)
	assert.Len(t, h.space().Touching(), 1)
}

// untilAsleep ticks until every listed body is asleep.
func untilAsleep(t *testing.T, h *worldHelper, ids []world.Entity) {
	t.Helper()

	for range 600 {
		asleep := true
		for _, e := range ids {
			asleep = asleep && !h.body(e).Awake
		}

		if asleep {
			return
		}

		h.tick()
	}

	require.Fail(t, "the bodies never fell asleep")
}
