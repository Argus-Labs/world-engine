package physics2d_test

import (
	"math"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/pkg/next/cardinal"
	physics "github.com/argus-labs/world-engine/pkg/next/cardinal/physics2d"
)

// TestQueries covers Raycast, OverlapAABB (narrow-phase), and CircleSweep, including edge cases
// (zero-length rays, zero-area boxes, reversed AABB corners, zero-radius sweeps, MaxFraction) and
// IncludeSensors across all three query APIs.
func TestQueries(t *testing.T) {
	t.Parallel()

	const (
		rayLen    = 20.0
		nearWallX = 5.0
		farWallX  = 10.0
		wallHalf  = 0.5
		sweepR    = 0.5
		postY     = 30.8
		postR     = 0.1
		plankY    = 40.0
	)

	var (
		nearWall, farWall, sensorWall, solidWall cardinal.Entity
		boxes                                    []cardinal.Entity
		sweepWall, post, plank                   cardinal.Entity
	)

	h := newWorld(t, withInit(func(h *worldHelper) {
		nearWall = h.spawn("near-wall", nearWallX, 0, body(physics.BodyTypeStatic, box(wallHalf, 2)))
		farWall = h.spawn("far-wall", farWallX, 0, body(physics.BodyTypeStatic, box(wallHalf, 2)))

		sensorWall = h.spawn("sensor-wall", nearWallX, 10,
			body(physics.BodyTypeStatic, asSensor(box(wallHalf, 2))))
		solidWall = h.spawn("solid-wall", farWallX, 10, body(physics.BodyTypeStatic, box(wallHalf, 2)))

		for _, x := range []float64{-4, 0, 4} {
			boxes = append(boxes, h.spawn("overlap-box", x, 20, body(physics.BodyTypeStatic, box(0.5, 0.5))))
		}

		sweepWall = h.spawn("sweep-wall", farWallX, 30, body(physics.BodyTypeStatic, box(wallHalf, 2)))
		post = h.spawn("offset-post", nearWallX, postY, body(physics.BodyTypeStatic, circle(postR)))
		plank = h.spawn("diagonal-plank", 0, plankY,
			body(physics.BodyTypeStatic, rotatedBy(box(2, 0.1), math.Pi/4)))
	}))

	h.tickN(4)

	// Raycast closest, reversed, miss, zero-length.
	surface := nearWallX - wallHalf
	hit := h.raycast(0, 0, rayLen, 0, nil)
	require.True(t, hit.Hit)
	assert.Equal(t, nearWall, hit.Entity)
	assert.Zero(t, hit.Shape)
	assert.InDelta(t, surface/rayLen, hit.Fraction, 1e-3)
	assert.InDelta(t, surface, hit.Point.X, 0.02)
	assert.InDelta(t, 0.0, hit.Point.Y, 0.02)
	assert.InDelta(t, -1.0, hit.Normal.X, 1e-3)
	assert.InDelta(t, 0.0, hit.Normal.Y, 1e-3)

	back := h.raycast(rayLen, 0, 0, 0, nil)
	assert.True(t, back.Hit && back.Entity == farWall)
	assert.InDelta(t, 1.0, back.Normal.X, 1e-3)
	assert.InDelta(t, 0.0, back.Normal.Y, 1e-3)

	miss := h.raycast(0, 50, rayLen, 50, nil)
	assert.False(t, miss.Hit)
	assert.Zero(t, miss.Fraction)
	assert.False(t, h.raycast(0, 0, 0, 0, nil).Hit)

	// Sensors across Raycast, OverlapAABB, and CircleSweep.
	withSensors := &physics.QueryFilter{CategoryBits: maskAll, MaskBits: maskAll, IncludeSensors: true}

	solid := h.raycast(0, 10, rayLen, 10, nil)
	assert.True(t, solid.Hit && solid.Entity == solidWall)
	assert.InDelta(t, farWallX-wallHalf, solid.Point.X, 0.02)

	raySensor := h.raycast(0, 10, rayLen, 10, withSensors)
	assert.True(t, raySensor.Hit && raySensor.Entity == sensorWall)
	assert.InDelta(t, nearWallX-wallHalf, raySensor.Point.X, 0.02)

	minX, maxX := nearWallX-wallHalf-1, farWallX+wallHalf+1
	ovDefault := h.overlapAABB(minX, 8, maxX, 12, nil)
	assert.True(t, overlapHits(ovDefault, solidWall))
	assert.False(t, overlapHits(ovDefault, sensorWall))

	ovSensor := h.overlapAABB(minX, 8, maxX, 12, withSensors)
	assert.True(t, overlapHits(ovSensor, sensorWall))
	assert.True(t, overlapHits(ovSensor, solidWall))

	startX, endX := nearWallX-wallHalf-5, farWallX+wallHalf
	swDefault := h.circleSweep(startX, 10, endX, 10, 0.4, 0, nil)
	assert.True(t, swDefault.Hit && swDefault.Entity == solidWall)

	swSensor := h.circleSweep(startX, 10, endX, 10, 0.4, 0, withSensors)
	assert.True(t, swSensor.Hit && swSensor.Entity == sensorWall)

	// OverlapAABB multi-hit, reversed corners, partial, degenerate, narrow-phase diagonal plank.
	all := h.overlapAABB(-5, 19, 5, 21, nil)
	for _, id := range boxes {
		assert.True(t, overlapHits(all, id))
	}

	assert.Len(t, all, len(boxes))
	assert.Len(t, h.overlapAABB(5, 21, -5, 19, nil), len(all))

	partial := h.overlapAABB(-5, 19, -3, 21, nil)
	assert.Len(t, partial, 1)
	assert.True(t, overlapHits(partial, boxes[0]))
	assert.Empty(t, h.overlapAABB(0, 19, 0, 21, nil))
	assert.Empty(t, h.overlapAABB(-5, 20, 5, 20, nil))
	assert.Empty(t, h.overlapAABB(-5, 49, 5, 51, nil))

	// An overlap that finds nothing is an empty list, never nil.
	assert.NotNil(t, h.overlapAABB(0, 19, 0, 21, nil))
	assert.NotNil(t, h.overlapAABB(-5, 49, 5, 51, nil))

	const probeX, probeDY = 1.4, -1.4

	probeY := plankY + probeDY
	assert.False(t, h.raycast(probeX, probeY+0.4, probeX, probeY-0.4, nil).Hit)
	assert.False(t, overlapHits(h.overlapAABB(probeX-0.05, probeY-0.05, probeX+0.05, probeY+0.05, nil), plank),
		"OverlapAABB must narrow-phase out empty AABB corners")
	assert.True(t, overlapHits(h.overlapAABB(1.35, plankY+1.35, 1.45, plankY+1.45, nil), plank))

	// CircleSweep fraction, MaxFraction, edge cases, and wide sweep reaching offset post.
	wantFrac := (farWallX - wallHalf - sweepR) / rayLen
	swHit := h.circleSweep(0, 30, rayLen, 30, sweepR, 0, nil)
	require.True(t, swHit.Hit)
	assert.Equal(t, sweepWall, swHit.Entity)
	assert.InDelta(t, wantFrac, swHit.Fraction, 2e-3)
	assert.InDelta(t, -1.0, swHit.Normal.X, 1e-2)
	assert.InDelta(t, 0.0, swHit.Normal.Y, 1e-2)
	assert.False(t, h.circleSweep(0, 30, rayLen, 30, sweepR, wantFrac/2, nil).Hit)
	assert.True(t, h.circleSweep(0, 30, rayLen, 30, sweepR, 1, nil).Hit)
	assert.False(t, h.circleSweep(0, 30, rayLen, 30, 0, 0, nil).Hit)
	assert.False(t, h.circleSweep(0, 30, 0, 30, sweepR, 0, nil).Hit)

	thinRay := h.raycast(0, 30, rayLen, 30, nil)
	assert.True(t, thinRay.Hit && thinRay.Entity != post)

	fat := h.circleSweep(0, 30, rayLen, 30, 1.0, 0, nil)
	assert.True(t, fat.Hit && fat.Entity == post)

	dy := postY - 30
	dx := math.Sqrt((1.0+postR)*(1.0+postR) - dy*dy)
	assert.InDelta(t, (5.0-dx)/rayLen, fat.Fraction, 5e-3)
}

// TestLifecycle covers mid-run create/destroy, teleport/velocity edits, structural shape resizes
// (circle, box, capsule radius & end centers), adding/removing shapes, refiltering, toggling
// sensor, body type changes, and retuning friction mid-slide.
func TestLifecycle(t *testing.T) {
	t.Parallel()

	const (
		crossSpeed = 2.0
		slideSpeed = 5.0
	)

	var (
		lateWall, doomedWall, mover                        cardinal.Entity
		growCircle, growBox, growCapsule, fatCapsule       cardinal.Entity
		filterWall, filterBox, controlWall, controlBox     cardinal.Entity
		sensorWall, sensorBox, freezer, thawed, multiShape cardinal.Entity
		gripLater, gripControl                             cardinal.Entity
	)

	zeroGLocked := func(shapes ...physics.ColliderShape) physics.PhysicsBody2D {
		pb := zeroG(shapes...)
		pb.FixedRotation = true

		return pb
	}

	h := newWorld(t, withInit(func(h *worldHelper) {
		doomedWall = h.spawn("doomed-wall", 0, 10, body(physics.BodyTypeStatic, box(1, 1)))
		mover = h.spawn("teleporter", 0, 20, zeroGLocked(box(0.5, 0.5)))

		growCircle = h.spawn("growing-circle", 0, 30, body(physics.BodyTypeStatic, circle(0.5)))
		growBox = h.spawn("growing-box", 0, 40, body(physics.BodyTypeStatic, box(0.5, 0.5)))
		growCapsule = h.spawn("lengthening-capsule", 0, 50,
			body(physics.BodyTypeStatic, capsule(vec(-0.5, 0), vec(0.5, 0), 0.3)))
		fatCapsule = h.spawn("fattening-capsule", 10, 50,
			body(physics.BodyTypeStatic, capsule(vec(-0.5, 0), vec(0.5, 0), 0.3)))

		filterWall = h.spawn("refiltered-wall", 5, 60, body(physics.BodyTypeStatic, box(0.5, 2)))
		filterBox = h.spawnMoving("refilter-probe", 0, 60, crossSpeed, 0,
			zeroGLocked(withFilter(box(0.5, 0.5), 0x1, 0x1, 0)))

		controlWall = h.spawn("control-wall", 5, 70,
			body(physics.BodyTypeStatic, withFilter(box(0.5, 2), 0x1, 0x1, 0)))
		controlBox = h.spawnMoving("control-probe", 0, 70, crossSpeed, 0,
			zeroGLocked(withFilter(box(0.5, 0.5), 0x1, 0x1, 0)))

		sensorWall = h.spawn("wall-turned-sensor", 5, 80, body(physics.BodyTypeStatic, box(0.5, 2)))
		sensorBox = h.spawnMoving("sensor-probe", 0, 80, crossSpeed, 0, zeroGLocked(box(0.5, 0.5)))

		freezer = h.spawn("frozen-mid-fall", 0, 90, body(physics.BodyTypeDynamic, circle(0.5)))
		h.spawn("thaw-pad", 20, 70, body(physics.BodyTypeStatic, box(3, 1)))
		thawed = h.spawn("thawed-body", 20, 100, body(physics.BodyTypeStatic, box(0.5, 0.5)))

		multiShape = h.spawn("growing-compound", 0, 110, body(physics.BodyTypeStatic, box(0.5, 0.5)))

		h.spawn("retune-pad", 0, 119, body(physics.BodyTypeStatic, withFriction(box(30, 1), 0.6)))
		gripLater = h.spawnMoving("gains-friction", -20, 120.5, slideSpeed, 0,
			body(physics.BodyTypeDynamic, withFriction(box(0.5, 0.5), 0)))

		h.spawn("retune-control-pad", 0, 129, body(physics.BodyTypeStatic, withFriction(box(30, 1), 0.6)))
		gripControl = h.spawnMoving("keeps-no-friction", -20, 130.5, slideSpeed, 0,
			body(physics.BodyTypeDynamic, withFriction(box(0.5, 0.5), 0)))
	}))

	hits := func(id cardinal.Entity, x, y float64) bool {
		res := h.raycast(x, y+4, x, y-4, nil)
		return res.Hit && res.Entity == id
	}
	spans := func(id cardinal.Entity, x, height float64) bool {
		res := h.raycast(x-6, height, x+6, height, nil)
		return res.Hit && res.Entity == id
	}

	// Tick 3: baseline probes before mutation.
	h.tickN(4)
	assert.False(t, hits(lateWall, 0, 0))
	assert.True(t, hits(doomedWall, 0, 10))
	assert.False(t, hits(growCircle, 1.2, 30))
	assert.False(t, hits(growBox, 1.2, 40))
	assert.False(t, hits(growCapsule, 2, 50))
	assert.False(t, spans(fatCapsule, 10, 51.5))
	assert.False(t, hits(multiShape, 3, 110))

	freezerY := h.pos(freezer).Y

	// Tick 30: apply all runtime mutations.
	h.tickN(27)
	lateWall = h.spawn("late-wall", 0, 0, body(physics.BodyTypeStatic, box(1, 1)))
	assert.True(t, h.destroy(doomedWall))
	h.setPos(mover, 8, 20)
	h.editShape0(growCircle, func(sh *physics.ColliderShape) { sh.Radius = 2 })
	h.editShape0(growBox, func(sh *physics.ColliderShape) { sh.HalfExtents = vec(2, 0.5) })
	h.editShape0(growCapsule, func(sh *physics.ColliderShape) {
		sh.CapsuleCenter1 = vec(-3, 0)
		sh.CapsuleCenter2 = vec(3, 0)
	})
	h.editShape0(fatCapsule, func(sh *physics.ColliderShape) { sh.Radius = 1.8 })
	h.editShape0(filterWall, func(sh *physics.ColliderShape) { sh.CategoryBits = 0x4; sh.MaskBits = 0x4 })
	h.editShape0(sensorWall, func(sh *physics.ColliderShape) { sh.IsSensor = true })
	h.editBody(freezer, func(pb *physics.PhysicsBody2D) { pb.BodyType = physics.BodyTypeStatic })
	h.editBody(thawed, func(pb *physics.PhysicsBody2D) { pb.BodyType = physics.BodyTypeDynamic })
	h.editBody(multiShape, func(pb *physics.PhysicsBody2D) { pb.Shapes.Append(atOffset(box(0.5, 0.5), 3, 0)) })
	h.editShape0(gripLater, func(sh *physics.ColliderShape) { sh.Friction = 0.9 })

	// Tick 45: verify geometry & body mutations took effect.
	h.tickN(15)
	assert.True(t, hits(lateWall, 0, 0))
	assert.False(t, hits(doomedWall, 0, 10))
	assert.False(t, h.alive(doomedWall))
	assert.InDelta(t, 8.0, h.pos(mover).X, 1e-9)
	assert.InDelta(t, 20.0, h.pos(mover).Y, 1e-9)
	assert.True(t, hits(growCircle, 1.2, 30))
	assert.True(t, hits(growBox, 1.2, 40))
	assert.True(t, spans(fatCapsule, 10, 51.5))
	assert.True(t, hits(growCapsule, 2, 50), "capsule center edits must rebuild fixture")
	assert.True(t, hits(multiShape, 3, 110))

	if res := h.raycast(3, 114, 3, 106, nil); res.Hit && res.Entity == multiShape {
		assert.Equal(t, 1, res.Shape)
	}

	assert.Less(t, freezerY-h.pos(freezer).Y, 2.0)
	assert.Less(t, h.pos(thawed).Y, 99.9)

	// Tick 90: remove appended shape and give mover velocity.
	h.tickN(45)
	freezerY = h.pos(freezer).Y
	h.editBody(multiShape, func(pb *physics.PhysicsBody2D) { pb.Shapes.Delete(1, pb.Shapes.Len()) })
	h.setVel(mover, crossSpeed, 0)

	// Tick 260: verify all long-running consequences.
	h.tickN(170)
	assert.False(t, hits(multiShape, 3, 110))
	assert.True(t, hits(multiShape, 0, 110))
	assert.InDelta(t, 8+crossSpeed*170.0/tickRate, h.pos(mover).X, 0.05)
	assert.InDelta(t, freezerY, h.pos(freezer).Y, 1e-9)
	assert.InDelta(t, 71.5, h.pos(thawed).Y, 0.15)

	assert.Zero(t, h.countBetween(contactBegin, filterBox, filterWall))
	assert.Greater(t, h.pos(filterBox).X, 6.0)
	assert.GreaterOrEqual(t, h.countBetween(contactBegin, controlBox, controlWall), 1)
	assert.Less(t, h.pos(controlBox).X, 4.6)

	assert.Zero(t, h.countBetween(contactBegin, sensorBox, sensorWall))
	assert.GreaterOrEqual(t, h.countBetween(triggerBegin, sensorBox, sensorWall), 1)
	assert.Greater(t, h.pos(sensorBox).X, 6.0)

	assert.Less(t, h.speed(gripLater), 0.05)
	assert.InDelta(t, slideSpeed, h.speed(gripControl), 0.05)
}

// TestStability verifies numerical sanity: 10-box stack settling, bounded deep-overlap recovery,
// 2 cm / 10 m / 100 m scale extremes, 6 km from origin, and zero drift for a resting body.
func TestStability(t *testing.T) {
	t.Parallel()

	const (
		stackCount = 10
		boxHalf    = 0.5
		stackGap   = 0.02
		farX       = -6000.0
	)

	var (
		stack                       []cardinal.Entity
		jamA, jamB, tiny, big, huge cardinal.Entity
		farBody, rester             cardinal.Entity
	)

	h := newWorld(t, withInit(func(h *worldHelper) {
		h.spawn("stack-floor", 0, groundY, body(physics.BodyTypeStatic, withFriction(box(10, 1), 0.6)))

		for i := range stackCount {
			y := boxHalf + float64(i)*(2*boxHalf+stackGap)
			stack = append(stack, h.spawn("stack-box", 0, y,
				body(physics.BodyTypeDynamic, withFriction(box(boxHalf, boxHalf), 0.6))))
		}

		h.spawn("jam-floor", 30, 29, body(physics.BodyTypeStatic, box(10, 1)))
		jamA = h.spawn("jammed-a", 30, 30.5, body(physics.BodyTypeDynamic, box(0.5, 0.5)))
		jamB = h.spawn("jammed-b", 30.1, 30.5, body(physics.BodyTypeDynamic, box(0.5, 0.5)))

		h.spawn("tiny-floor", 0, 59, body(physics.BodyTypeStatic, box(2, 1)))
		tiny = h.spawn("tiny-ball", 0, 62, body(physics.BodyTypeDynamic, circle(0.01)))

		h.spawn("big-floor", 0, 99, body(physics.BodyTypeStatic, box(20, 1)))
		big = h.spawn("big-box", 0, 108, body(physics.BodyTypeDynamic, box(5, 5)))

		h.spawn("huge-floor", 0, 299, body(physics.BodyTypeStatic, box(80, 1)))
		huge = h.spawn("huge-box", 0, 355, body(physics.BodyTypeDynamic, box(50, 50)))

		h.spawn("far-floor", farX, groundY, body(physics.BodyTypeStatic, box(10, 1)))
		farBody = h.spawn("far-ball", farX, 8, body(physics.BodyTypeDynamic, circle(0.5)))

		h.spawn("rest-pad", 0, 199, body(physics.BodyTypeStatic, box(3, 1)))
		rester = h.spawn("resting-box", 0, 200.5, body(physics.BodyTypeDynamic, box(0.5, 0.5)))
	}))

	jamPeak := 0.0

	for tick := range 401 {
		h.tick()

		if sp := h.speed(jamA); sp > jamPeak {
			jamPeak = sp
		}

		if tick == 200 {
			a, b := h.pos(jamA), h.pos(jamB)
			sep := math.Abs(a.X - b.X)
			assert.Greater(t, sep, 0.9)
			assert.Less(t, sep, 1.6)
			assert.Less(t, jamPeak, 5.0)
			assert.Less(t, math.Abs(a.X-30), 2.0)
		}
	}

	var maxSpeed, maxDrift float64

	for i, id := range stack {
		pos := h.pos(id)
		wantY := boxHalf + float64(i)*2*boxHalf
		assert.InDelta(t, wantY, pos.Y, 0.2, "stack layer %d", i)

		maxDrift = max(maxDrift, math.Abs(pos.X))
		maxSpeed = max(maxSpeed, h.speed(id))
	}

	assert.Less(t, maxSpeed, 0.05)
	assert.Less(t, maxDrift, 0.3)

	assert.InDelta(t, 60.01, h.pos(tiny).Y, 0.03)
	assert.Less(t, h.speed(tiny), 0.05)
	assert.InDelta(t, 105.0, h.pos(big).Y, 0.05)
	assert.Less(t, h.speed(big), 0.05)
	assert.InDelta(t, 350.0, h.pos(huge).Y, 0.05)
	assert.Less(t, h.speed(huge), 0.05)

	far := h.pos(farBody)
	assert.InDelta(t, 0.5, far.Y, 0.2)
	assert.InDelta(t, farX, far.X, 0.2)
	assert.Less(t, h.speed(farBody), 0.05)

	assert.InDelta(t, 0.0, h.pos(rester).X, 0.05)
	assert.InDelta(t, 200.5, h.pos(rester).Y, 0.05)
	assert.Less(t, h.speed(rester), 0.02)
	assert.InDelta(t, 0.0, math.Abs(h.angVel(rester)), 0.02)
}

// resetDriftVX is the speed of the body TestReset lets drift in zero gravity.
const resetDriftVX = 1.0

// resetScenario is the world TestReset drops the Box2D world of, run up to the cut: a box at rest
// on a pad, a body drifting in zero gravity, a sensor gate, and a wall to query. It also holds
// what the test read at the cut.
type resetScenario struct {
	h *worldHelper

	pad, rester, drifter, gate, visitor, wall cardinal.Entity
	// The visitor falls through the gate and is long gone at the cut. These two are not in the
	// plugin's test: they float inside the gate, one asleep and one awake, so that trigger pairs
	// are live when the world is dropped.
	dozer, hoverer cardinal.Entity

	restPos, driftPos, driftVel   physics.Vec2
	begins, ends, trigs, trigEnds int
	wallRay                       physics.RaycastResult
	pairs                         []physics.ContactPair
}

func newResetScenario(t *testing.T) *resetScenario {
	t.Helper()

	s := &resetScenario{}

	s.h = newWorld(t, withInit(func(h *worldHelper) {
		s.pad = h.spawn("reset-pad", 0, -1, body(physics.BodyTypeStatic, box(4, 1)))
		s.rester = h.spawn("reset-rester", 0, 3, body(physics.BodyTypeDynamic, box(0.5, 0.5)))

		drift := zeroG(circle(0.5))
		drift.SleepingAllowed = false
		s.drifter = h.spawnMoving("reset-drifter", -40, 20, resetDriftVX, 0, drift)

		s.gate = h.spawn("reset-gate", 20, 40, body(physics.BodyTypeStatic, asSensor(box(3, 3))))
		s.visitor = h.spawn("reset-visitor", 20, 40, body(physics.BodyTypeDynamic, circle(0.5)))

		s.wall = h.spawn("reset-wall", 10, 60, body(physics.BodyTypeStatic, box(1, 3)))

		s.dozer = h.spawn("reset-dozer", 18, 42, zeroG(circle(0.5)))

		hover := zeroG(circle(0.5))
		hover.SleepingAllowed = false
		s.hoverer = h.spawn("reset-hoverer", 22, 42, hover)
	}))
	h := s.h

	// Nudge visitor out and back in so the gate has seen it enter more than once.
	h.tickN(61)
	h.setPos(s.visitor, 24, 40)
	h.tickN(60)
	h.setPos(s.visitor, 20, 40)
	h.tickN(330)

	s.restPos = h.pos(s.rester)
	s.driftPos = h.pos(s.drifter)
	s.driftVel = h.vel(s.drifter)
	s.begins = h.countBetween(contactBegin, s.rester, s.pad)
	s.ends = h.countBetween(contactEnd, s.rester, s.pad)
	s.trigs = h.countBetween(triggerBegin, s.visitor, s.gate)
	s.trigEnds = h.countBetween(triggerEnd, s.visitor, s.gate)
	s.pairs = h.activePairs()

	s.wallRay = h.raycast(10, 66, 10, 54, nil)
	require.True(t, s.wallRay.Hit && s.wallRay.Entity == s.wall)
	require.GreaterOrEqual(t, s.begins, 1)
	require.GreaterOrEqual(t, s.trigs, 1)

	require.True(t, scenarioHasPair(s.pairs, s.rester, s.pad), "a contact is live at the cut")
	require.False(t, h.body(s.rester).Awake, "the box at rest is asleep at the cut")
	require.False(t, scenarioHasPair(s.pairs, s.visitor, s.gate), "the visitor has left the gate")
	require.False(t, h.body(s.dozer).Awake, "the dozer is asleep at the cut")
	require.True(t, h.body(s.hoverer).Awake, "the hoverer is awake at the cut")

	for _, id := range []cardinal.Entity{s.dozer, s.hoverer} {
		require.True(t, scenarioHasPair(s.pairs, id, s.gate), "%s overlaps the gate at the cut", h.label(id))
		require.Equal(t, 1, h.countBetween(triggerBegin, id, s.gate))
		require.Zero(t, h.countBetween(triggerEnd, id, s.gate))
	}

	return s
}

// checkNothingReplayed checks that the rebuild sent no signal: a new Box2D world reports every
// overlap as new, and the module tells the pairs that were already touching from the list it
// keeps.
func (s *resetScenario) checkNothingReplayed(t *testing.T) {
	t.Helper()

	h := s.h

	assert.Equal(t, s.begins, h.countBetween(contactBegin, s.rester, s.pad))
	assert.Equal(t, s.ends, h.countBetween(contactEnd, s.rester, s.pad))
	assert.Equal(t, s.trigs, h.countBetween(triggerBegin, s.visitor, s.gate))
	assert.Equal(t, s.trigEnds, h.countBetween(triggerEnd, s.visitor, s.gate))

	for _, id := range []cardinal.Entity{s.dozer, s.hoverer} {
		assert.Equal(t, 1, h.countBetween(triggerBegin, id, s.gate), "%s enters the gate once", h.label(id))
		assert.Zero(t, h.countBetween(triggerEnd, id, s.gate), "%s never leaves the gate", h.label(id))
	}

	assert.Equal(t, s.pairs, h.activePairs(), "the pairs touching are the ones the old world left")
}

// checkRebuildTick is run after the first tick that follows an invalidation. That tick builds a
// new Box2D world and steps it: the drifter is one step further, the box at rest stays at rest,
// and no contact or trigger signal is repeated.
func (s *resetScenario) checkRebuildTick(t *testing.T) {
	t.Helper()

	h := s.h

	// The plugin did not step on this tick and the box did not move at all. Here the tick is
	// stepped, but the box was asleep at the cut and is built asleep: it does not move by a bit.
	assert.Equal(t, s.restPos, h.pos(s.rester), "a body asleep at the cut is where it was")
	assert.False(t, h.body(s.rester).Awake, "a body asleep at the cut is still asleep")
	assert.Zero(t, h.speed(s.rester))
	assert.False(t, h.body(s.dozer).Awake, "a body asleep in a sensor is still asleep")
	assert.Equal(t, s.driftVel, h.vel(s.drifter), "a body adrift in zero gravity keeps its velocity exactly")
	assert.InDelta(t, s.driftPos.X+resetDriftVX/tickRate, h.pos(s.drifter).X, 1e-9,
		"the rebuild tick advances the simulation by one step")
	assert.InDelta(t, s.driftPos.Y, h.pos(s.drifter).Y, 1e-9)

	s.checkNothingReplayed(t)

	after := h.raycast(10, 66, 10, 54, nil)
	assert.True(t, after.Hit && after.Entity == s.wall)
	assert.InDelta(t, s.wallRay.Fraction, after.Fraction, 1e-4)
}

// checkResumed is run 69 ticks after the rebuild tick: the simulation went on from where the old
// world left it, one step a tick.
func (s *resetScenario) checkResumed(t *testing.T) {
	t.Helper()

	h := s.h

	assert.Equal(t, s.restPos, h.pos(s.rester), "nothing woke the box at rest")
	assert.False(t, h.body(s.rester).Awake)
	assert.InDelta(t, s.driftPos.X+resetDriftVX*70/tickRate, h.pos(s.drifter).X, 1e-9,
		"70 steps since the cut: the rebuild tick and 69 more")

	s.checkNothingReplayed(t)
}

// TestReset covers the shard dropping the Box2D world of a live world with moving bodies, resting
// contacts, sensor overlaps, and queries: the next tick rebuilds the world from the tables and
// steps it, replays no events, and the simulation resumes cleanly on subsequent ticks. It was the
// test of the plugin's Reset; the module has none, and the shard invalidates the world instead.
func TestReset(t *testing.T) {
	t.Parallel()

	// The step finds no world, builds one and steps it in the same tick.
	t.Run("step rebuilds", func(t *testing.T) {
		t.Parallel()

		s := newResetScenario(t)
		h := s.h

		h.invalidate()
		require.True(t, scenarioWorldDropped(h), "an invalidation drops the Box2D world")

		h.tick()
		require.False(t, scenarioWorldDropped(h))
		s.checkRebuildTick(t)

		// Subsequent ticks continue simulating cleanly.
		h.tickN(69)
		s.checkResumed(t)
	})

	// A query that runs before the next step builds the world itself and answers from the tables.
	// The plugin's queries found nothing until the next tick had rebuilt.
	t.Run("query rebuilds", func(t *testing.T) {
		t.Parallel()

		s := newResetScenario(t)
		h := s.h

		h.invalidate()
		require.True(t, scenarioWorldDropped(h), "an invalidation drops the Box2D world")

		ray := h.raycast(10, 66, 10, 54, nil)
		assert.True(t, ray.Hit && ray.Entity == s.wall)
		assert.InDelta(t, s.wallRay.Fraction, ray.Fraction, 1e-4)
		assert.False(t, scenarioWorldDropped(h), "the query built a world")
		assert.True(t, overlapHits(h.overlapAABB(8, 56, 12, 64, nil), s.wall))

		sweep := h.circleSweep(10, 66, 10, 54, 0.5, 0, nil)
		assert.True(t, sweep.Hit && sweep.Entity == s.wall)

		// Building a world for a query steps nothing.
		assert.Equal(t, s.driftPos, h.pos(s.drifter))
		assert.Equal(t, s.restPos, h.pos(s.rester))

		h.tick()
		s.checkRebuildTick(t)

		h.tickN(69)
		s.checkResumed(t)
	})
}
