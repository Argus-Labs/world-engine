package physics2d_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/pkg/next/cardinal"
	physics "github.com/argus-labs/world-engine/pkg/next/cardinal/physics2d"
)

// resetDiffScene holds the floor, sensor, falling ball and optional second target box used to
// exercise the contact diff of the step that follows an invalidation.
type resetDiffScene struct {
	h      *worldHelper
	floor  cardinal.Entity
	sensor cardinal.Entity
	ball   cardinal.Entity
	newBox cardinal.Entity
}

func newResetDiffScene(t *testing.T, withNewBox bool) *resetDiffScene {
	t.Helper()

	sc := &resetDiffScene{h: newWorld(t)}

	sc.floor = sc.h.spawn("floor", 0, -0.25, body(physics.BodyTypeStatic, physics.ColliderShape{
		ShapeType:    physics.ShapeTypeBox,
		HalfExtents:  vec(20, 0.25),
		Friction:     0.6,
		CategoryBits: 0x0001,
		MaskBits:     0xFFFF,
	}))
	sc.ball = sc.h.spawn("ball", 0, 5.2, body(physics.BodyTypeDynamic, physics.ColliderShape{
		ShapeType:    physics.ShapeTypeCircle,
		Radius:       0.4,
		Friction:     0.3,
		Restitution:  0.05,
		Density:      1,
		CategoryBits: 0x0001,
		MaskBits:     0xFFFF,
	}))
	sc.sensor = sc.h.spawn("sensor", 0, 2, body(physics.BodyTypeStatic, physics.ColliderShape{
		ShapeType:    physics.ShapeTypeCircle,
		Radius:       2.5,
		IsSensor:     true,
		CategoryBits: 0x0001,
		MaskBits:     0xFFFF,
	}))

	if withNewBox {
		sc.newBox = sc.h.spawn("new_box", 5, 1, body(physics.BodyTypeStatic, physics.ColliderShape{
			ShapeType:    physics.ShapeTypeBox,
			HalfExtents:  vec(0.5, 0.5),
			Friction:     0.5,
			CategoryBits: 0x0001,
			MaskBits:     0xFFFF,
		}))
	}

	return sc
}

type emittedContactCounts struct {
	contactBeginBallFloor  int
	contactEndBallFloor    int
	triggerBeginBallSensor int
	triggerEndBallSensor   int
	contactBeginBallNewBox int
}

// stepAndCount runs n ticks and counts the contact signals they sent about the ball.
func (sc *resetDiffScene) stepAndCount(n int) emittedContactCounts {
	sc.h.t.Helper()

	from := len(sc.h.events)
	sc.h.tickN(n)

	var out emittedContactCounts

	for _, e := range sc.h.events[from:] {
		switch e.kind {
		case contactBegin:
			if e.involves(sc.ball, sc.floor) {
				out.contactBeginBallFloor++
			}

			if !sc.newBox.IsZero() && e.involves(sc.ball, sc.newBox) {
				out.contactBeginBallNewBox++
			}
		case contactEnd:
			if e.involves(sc.ball, sc.floor) {
				out.contactEndBallFloor++
			}
		case triggerBegin:
			if e.involves(sc.ball, sc.sensor) {
				out.triggerBeginBallSensor++
			}
		case triggerEnd:
			if e.involves(sc.ball, sc.sensor) {
				out.triggerEndBallSensor++
			}
		}
	}

	return out
}

// pairsOfBall returns the persisted pairs the ball is in. The floor and the sensor overlap too,
// and that pair stays for the whole run.
func (sc *resetDiffScene) pairsOfBall() []physics.ContactPair {
	var out []physics.ContactPair

	for _, p := range sc.h.activePairs() {
		if p.EntityA == sc.ball || p.EntityB == sc.ball {
			out = append(out, p)
		}
	}

	return out
}

// TestResetContactDiff_StalePairsEmitSyntheticEnds verifies that when the game teleports a
// resting ball back above the floor and the sensor and the Box2D world is dropped before the next
// step, that step compares the persisted ActiveContacts with what touches in the rebuilt world and
// ends both stale pairs, once each, in the tick of the rebuild. The ball then falls again and both
// pairs begin afresh.
func TestResetContactDiff_StalePairsEmitSyntheticEnds(t *testing.T) {
	t.Parallel()

	sc := newResetDiffScene(t, false)

	// Let the ball fall through the sensor and settle on the floor.
	pre := sc.stepAndCount(140)
	require.Positive(t, pre.triggerBeginBallSensor, "the ball should enter the sensor before the invalidation")
	require.Positive(t, pre.contactBeginBallFloor, "the ball should hit the floor before the invalidation")
	require.Less(t, sc.h.pos(sc.ball).Y, 2.0, "the ball should rest near the floor before the invalidation")
	require.Len(t, sc.pairsOfBall(), 2, "ball-floor and ball-sensor are the persisted pairs")

	// Teleport the ball back to its spawn height and drop the Box2D world.
	sc.h.setPos(sc.ball, 0, 5.2)
	sc.h.invalidate()
	require.False(t, miscWorldBuilt(sc.h), "there is no world right after an invalidation")

	// The rebuild steps in the same tick, so the diff is in that tick.
	diff := sc.stepAndCount(1)
	require.True(t, miscWorldBuilt(sc.h), "the next step rebuilds the world")
	assert.Equal(t, 1, diff.contactEndBallFloor, "the rebuild tick ends the stale ball-floor contact")
	assert.Equal(t, 1, diff.triggerEndBallSensor, "the rebuild tick ends the stale ball-sensor overlap")
	assert.Zero(t, diff.contactBeginBallFloor, "nothing begins: the ball touches nothing")
	assert.Zero(t, diff.triggerBeginBallSensor, "nothing begins: the ball is above the sensor")
	assert.Empty(t, sc.pairsOfBall(), "no pair of the ball is left in ActiveContacts")

	settle := sc.stepAndCount(3)
	assert.Zero(t, settle.contactEndBallFloor, "a pair ends once")
	assert.Zero(t, settle.triggerEndBallSensor, "a pair ends once")

	// The ball falls again: fresh TriggerBegin and ContactBegin, and it lands near the floor.
	post := sc.stepAndCount(140)
	require.Positive(t, post.triggerBeginBallSensor, "the ball should enter the sensor again")
	require.Positive(t, post.contactBeginBallFloor, "the ball should hit the floor again")
	require.Less(t, sc.h.pos(sc.ball).Y, 2.0, "the ball's Transform2D should show the second landing")
}

// TestResetContactDiff_StaleAndNewOverlapEmitEndsAndBegin verifies that when the game moves a
// resting ball onto a different static box and the Box2D world is dropped before the next step,
// that step ends the two stale pairs (ball-floor, ball-sensor) and begins the new one
// (ball-newBox), all in the tick of the rebuild.
func TestResetContactDiff_StaleAndNewOverlapEmitEndsAndBegin(t *testing.T) {
	t.Parallel()

	sc := newResetDiffScene(t, true)

	// Let the ball land on the floor inside the sensor.
	pre := sc.stepAndCount(140)
	require.Positive(t, pre.triggerBeginBallSensor, "the ball should enter the sensor before the invalidation")
	require.Positive(t, pre.contactBeginBallFloor, "the ball should hit the floor before the invalidation")

	// Move the ball onto newBox, away from the floor and the sensor, and drop the Box2D world.
	sc.h.setPos(sc.ball, 5, 1.3)
	sc.h.invalidate()

	diff := sc.stepAndCount(1)
	require.True(t, miscWorldBuilt(sc.h), "the next step rebuilds the world")
	assert.Equal(t, 1, diff.contactEndBallFloor, "the rebuild tick ends the stale ball-floor contact")
	assert.Equal(t, 1, diff.triggerEndBallSensor, "the rebuild tick ends the stale ball-sensor overlap")
	assert.Equal(t, 1, diff.contactBeginBallNewBox, "the rebuild tick begins the new ball-newBox contact")

	pairs := sc.pairsOfBall()
	require.Len(t, pairs, 1, "ball-newBox is the only pair of the ball left")
	assert.Equal(t, sc.ball, pairs[0].EntityA, "the pair is ordered by entity")
	assert.Equal(t, sc.newBox, pairs[0].EntityB)

	settle := sc.stepAndCount(4)
	assert.Zero(t, settle.contactEndBallFloor, "a pair ends once")
	assert.Zero(t, settle.triggerEndBallSensor, "a pair ends once")
	assert.Zero(t, settle.contactBeginBallNewBox, "a pair begins once while it keeps touching")
}
