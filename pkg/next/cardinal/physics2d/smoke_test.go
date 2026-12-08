package physics2d_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	physics "github.com/argus-labs/world-engine/pkg/next/cardinal/physics2d"
)

// TestBallFallsLandsAndSleeps is the smallest end-to-end run: gravity pulls a ball onto a floor,
// the contact is signalled once, the ball falls asleep, a ray finds it, and a rebuild of the
// Box2D world repeats nothing.
func TestBallFallsLandsAndSleeps(t *testing.T) {
	t.Parallel()

	h := newWorld(t)
	floor := h.spawn("floor", 0, groundY, ground(10))
	ball := h.spawn("ball", 0, 3, body(physics.BodyTypeDynamic, circle(0.5)))

	h.tickN(10)
	require.Less(t, h.pos(ball).Y, 3.0, "gravity moves the ball")
	require.True(t, h.body(ball).Awake)

	h.tickN(200)
	assert.InDelta(t, 0.5, h.pos(ball).Y, 0.02, "the ball rests on the floor")
	assert.Equal(t, 1, h.countBetween(contactBegin, ball, floor))
	assert.Zero(t, h.countBetween(contactEnd, ball, floor))
	assert.False(t, h.body(ball).Awake, "the ball fell asleep")
	assert.Len(t, h.activePairs(), 1)

	hit := h.raycast(0, 5, 0, -5, nil)
	require.True(t, hit.Hit)
	assert.Equal(t, ball, hit.Entity)

	h.invalidate()
	h.tickN(5)
	assert.Equal(t, 1, h.countBetween(contactBegin, ball, floor), "a rebuild does not repeat the Begin")
	assert.Zero(t, h.countBetween(contactEnd, ball, floor))
	assert.False(t, h.body(ball).Awake, "nor wake the ball")
}

// TestStepFollowsTheTickRate pins the length of a step to the shard's tick rate: a kinematic body
// moving at one metre a second has gone one metre after a second's worth of ticks, at any rate.
// It also turns a sleeping body by hand, which wakes it and reads back as the angle written.
func TestStepFollowsTheTickRate(t *testing.T) {
	t.Parallel()

	for _, hz := range []int{20, 30, 60, 128} {
		h := newWorld(t, withTickRate(hz), withZeroGravity())
		cart := h.spawnMoving("cart", 0, 0, 1, 0, body(physics.BodyTypeKinematic, box(0.5, 0.5)))
		parked := body(physics.BodyTypeDynamic, box(0.5, 0.5))
		parked.Awake = false
		crate := h.spawn("crate", 0, 5, parked)

		h.tickN(hz)
		assert.InDelta(t, 1.0, h.pos(cart).X, 1e-9, "%d Hz", hz)
		require.False(t, h.body(crate).Awake, "%d Hz: spawned asleep, the crate stays asleep", hz)

		h.setRot(crate, 1.25)
		h.tick()
		assert.True(t, h.body(crate).Awake, "%d Hz: turning a sleeping body wakes it", hz)
		assert.InDelta(t, 1.25, h.rot(crate), 1e-12, "%d Hz", hz)
	}
}
