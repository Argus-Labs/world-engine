package physics2d_test

import (
	"math"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/pkg/next/cardinal"
	physics "github.com/argus-labs/world-engine/pkg/next/cardinal/physics2d"
)

// TestMaterial verifies Box2D material combining rules: friction as sqrt(a*b), restitution as
// max(a,b), and density translating to mass and momentum.
func TestMaterial(t *testing.T) {
	t.Parallel()

	const (
		dropY        = 6.0
		firstImpact  = 66
		slideCheck   = 180
		finalTick    = 200
		floorFrict   = 0.6
		slideSpeed   = 5.0
		headOnSpeed  = 3.0
		heavyDensity = 10.0
	)

	var (
		deadBall, bouncyBall, slickBox, grippyBox cardinal.Entity
		heavy, light, evenA, evenB                cardinal.Entity
	)

	h := newWorld(t, withInit(func(h *worldHelper) {
		h.spawn("bounce-floor", -30, groundY, body(physics.BodyTypeStatic, withFriction(box(20, 1), floorFrict)))
		deadBall = h.spawn("restitution-0", -40, dropY, body(physics.BodyTypeDynamic, circle(0.5)))
		bouncyBall = h.spawn("restitution-0.8", -30, dropY,
			body(physics.BodyTypeDynamic, withRestitution(circle(0.5), 0.8)))

		h.spawn("slick-platform", 0, 9, body(physics.BodyTypeStatic, withFriction(box(30, 1), floorFrict)))
		slickBox = h.spawnMoving("friction-0", -25, 10.5, slideSpeed, 0,
			body(physics.BodyTypeDynamic, withFriction(box(0.5, 0.5), 0)))

		h.spawn("grippy-platform", 0, 19, body(physics.BodyTypeStatic, withFriction(box(30, 1), floorFrict)))
		grippyBox = h.spawnMoving("friction-0.9", -5, 20.5, slideSpeed, 0,
			body(physics.BodyTypeDynamic, withFriction(box(0.5, 0.5), 0.9)))

		heavy = h.spawnMoving("density-10", 40, 30, headOnSpeed, 0,
			zeroG(withDensity(box(0.5, 0.5), heavyDensity)))
		light = h.spawnMoving("density-1", 50, 30, -headOnSpeed, 0, zeroG(box(0.5, 0.5)))

		evenA = h.spawnMoving("even-mass-a", 40, 40, headOnSpeed, 0, zeroG(box(0.5, 0.5)))
		evenB = h.spawnMoving("even-mass-b", 50, 40, -headOnSpeed, 0, zeroG(box(0.5, 0.5)))
	}))

	apex := map[cardinal.Entity]float64{}

	for tick := range finalTick + 1 {
		h.tick()

		if tick >= firstImpact {
			for _, id := range []cardinal.Entity{deadBall, bouncyBall} {
				if y := h.pos(id).Y; y > apex[id] {
					apex[id] = y
				}
			}
		}

		if tick == slideCheck {
			slickX, grippyX := h.pos(slickBox).X, h.pos(grippyBox).X
			assert.InDelta(t, slideSpeed, h.speed(slickBox), 0.05, "sqrt(0*0.6)==0 stays frictionless")
			assert.InDelta(t, -25+slideSpeed*float64(slideCheck)/tickRate, slickX, 0.3)
			assert.Less(t, h.speed(grippyBox), 0.05)
			assert.Less(t, grippyX+5, 3.0)
			assert.Greater(t, grippyX+5, 0.2)
		}
	}

	dead, bouncy := apex[deadBall], apex[bouncyBall]
	assert.Greater(t, bouncy, 1.5, "restitution mixes as max(a,b)")
	assert.Less(t, dead, 0.75)
	assert.Greater(t, bouncy-dead, 1.0)
	assert.InDelta(t, 0.5, h.pos(deadBall).Y, 0.15)

	heavyV, lightV := h.vel(heavy).X, h.vel(light).X
	assert.GreaterOrEqual(t, h.countBetween(contactBegin, heavy, light), 1)
	assert.Greater(t, heavyV, 1.0)
	assert.Greater(t, lightV, 0.5)
	assert.Less(t, heavyV, headOnSpeed)

	assert.GreaterOrEqual(t, h.countBetween(contactBegin, evenA, evenB), 1)
	assert.InDelta(t, 0.0, h.vel(evenA).X, 0.2)
	assert.InDelta(t, 0.0, h.vel(evenB).X, 0.2)
}

// TestFiltering covers category/mask agreement, asymmetric masks, group index overrides, full
// 64-bit category widths, and query filtering rules.
func TestFiltering(t *testing.T) {
	t.Parallel()

	const (
		gap        = 10.0
		closing    = 2.0
		highBitA   = uint64(1) << 40
		highBitB   = uint64(1) << 41
		queryCat   = uint64(0x8)
		queryOther = uint64(0x10)
	)

	type pairSpec struct {
		name            string
		row             float64
		lCat, lMask     uint64
		rCat, rMask     uint64
		lGroup, rGroup  int32
		shouldHit       bool
		leftID, rightID cardinal.Entity
	}

	specs := []pairSpec{
		{name: "category/mask agree", row: 0, lCat: 0x1, lMask: 0x2, rCat: 0x2, rMask: 0x1, shouldHit: true},
		{name: "category/mask disagree", row: 10, lCat: 0x1, lMask: 0x2, rCat: 0x4, rMask: 0x4, shouldHit: false},
		{name: "only one side agrees", row: 20, lCat: 0x1, lMask: 0xFFFF, rCat: 0x2, rMask: 0x2, shouldHit: false},
		{name: "same negative group", row: 30, lCat: catAll, lMask: maskAll, rCat: catAll, rMask: maskAll,
			lGroup: -5, rGroup: -5, shouldHit: false},
		{name: "same positive group", row: 40, lCat: 0x1, lMask: 0x1, rCat: 0x2, rMask: 0x2,
			lGroup: 7, rGroup: 7, shouldHit: true},
		{name: "matching bit 40", row: 50, lCat: highBitA, lMask: highBitA, rCat: highBitA, rMask: highBitA,
			shouldHit: true},
		{name: "differing high bits", row: 60, lCat: highBitA, lMask: highBitA, rCat: highBitB, rMask: highBitB,
			shouldHit: false},
		{name: "different groups fall back to masks", row: 70, lCat: 0x1, lMask: 0x2, rCat: 0x2, rMask: 0x1,
			lGroup: 3, rGroup: -4, shouldHit: true},
	}

	mover := func(cat, mask uint64, group int32) physics.PhysicsBody2D {
		pb := zeroG(withFilter(box(0.5, 0.5), cat, mask, group))
		pb.FixedRotation = true

		return pb
	}

	var queryWall, groupedWall cardinal.Entity

	h := newWorld(t, withInit(func(h *worldHelper) {
		for i := range specs {
			sp := &specs[i]
			sp.leftID = h.spawnMoving(sp.name+"/left", 0, sp.row, closing, 0,
				mover(sp.lCat, sp.lMask, sp.lGroup))
			sp.rightID = h.spawnMoving(sp.name+"/right", gap, sp.row, -closing, 0,
				mover(sp.rCat, sp.rMask, sp.rGroup))
		}

		queryWall = h.spawn("query-wall", 0, 100,
			body(physics.BodyTypeStatic, withFilter(box(1, 1), queryCat, maskAll, 0)))
		groupedWall = h.spawn("grouped-wall", 10, 100,
			body(physics.BodyTypeStatic, withFilter(box(1, 1), queryCat, maskAll, -5)))
	}))

	h.tickN(4)

	assert.True(t, h.raycast(0, 105, 0, 95, &physics.QueryFilter{CategoryBits: maskAll, MaskBits: queryCat}).Hit)
	assert.False(t, h.raycast(0, 105, 0, 95, &physics.QueryFilter{CategoryBits: maskAll, MaskBits: queryOther}).Hit)
	assert.False(t, h.raycast(0, 105, 0, 95, &physics.QueryFilter{CategoryBits: 0, MaskBits: maskAll}).Hit)
	assert.True(t, overlapHits(h.overlapAABB(9, 99, 11, 101, nil), groupedWall), "queries ignore group index")
	assert.True(t, overlapHits(h.overlapAABB(-1, 99, 1, 101, nil), queryWall))
	assert.False(t, overlapHits(
		h.overlapAABB(-1, 99, 1, 101, &physics.QueryFilter{CategoryBits: maskAll, MaskBits: queryOther}),
		queryWall))

	h.tickN(237)

	for _, sp := range specs {
		leftX, rightX := h.pos(sp.leftID).X, h.pos(sp.rightID).X
		contacts := h.countBetween(contactBegin, sp.leftID, sp.rightID)

		if sp.shouldHit {
			assert.GreaterOrEqual(t, contacts, 1, "%s should collide", sp.name)
			assert.Less(t, leftX, rightX, "%s should not pass through", sp.name)
			assert.Less(t, h.speed(sp.leftID), closing, "%s should slow on impact", sp.name)
		} else {
			assert.Zero(t, contacts, "%s should raise no contact", sp.name)
			assert.Greater(t, leftX-rightX, 0.0, "%s should pass through", sp.name)
			assert.InDelta(t, closing, h.speed(sp.leftID), 1e-3, "%s keeps speed", sp.name)
		}
	}
}

// TestSensors covers trigger begin/end routing, compound sensor slots, static visitors, sleeping
// sensor bodies, disabled bodies, sensor-vs-sensor overlaps, destroying a sensor mid-overlap, and
// which side of a trigger payload the sensor is on.
func TestSensors(t *testing.T) {
	t.Parallel()

	const (
		visitorStart = 8.0
		visitorStop  = 2.0
		visitorSpeed = 0.05
		sleepStart   = 90
	)

	sensorBody := func(sh physics.ColliderShape) physics.PhysicsBody2D {
		return body(physics.BodyTypeStatic, asSensor(sh))
	}

	var (
		floor, fallSensor, faller, compound, visitor cardinal.Entity
		staticGate, staticBlock, sleepy, sleepVisit  cardinal.Entity
		offGate, gateA, gateB, doomedGate, sitter    cardinal.Entity
		earlyBlock, lateGate                         cardinal.Entity
	)

	h := newWorld(t, withInit(func(h *worldHelper) {
		floor = h.spawn("catch-floor", 0, -15, body(physics.BodyTypeStatic, box(6, 1)))
		fallSensor = h.spawn("fall-sensor", 0, 0, sensorBody(circle(2)))
		faller = h.spawn("faller", 0, 10, body(physics.BodyTypeDynamic, circle(0.5)))

		compound = h.spawn("compound-gate", 0, 20, body(physics.BodyTypeStatic,
			box(0.5, 0.5), asSensor(circle(2))))
		visitor = h.spawn("gate-visitor", visitorStart, 20, body(physics.BodyTypeManual, box(0.5, 0.5)))

		staticGate = h.spawn("static-gate", 0, 40, sensorBody(box(2, 2)))

		h.spawn("sleep-platform", 0, 59, body(physics.BodyTypeStatic, box(3, 1)))
		sleepy = h.spawn("sleeping-sensor-body", 0, 60.5, body(physics.BodyTypeDynamic,
			box(0.5, 0.5), asSensor(circle(2))))
		sleepVisit = h.spawn("sleep-visitor", visitorStart, 60.5, body(physics.BodyTypeManual, box(0.5, 0.5)))

		off := sensorBody(box(2, 2))
		off.Active = false
		offGate = h.spawn("disabled-gate", 0, 80, off)

		gateA = h.spawn("sensor-a", 0, 100, sensorBody(box(2, 2)))
		doomedGate = h.spawn("doomed-gate", 0, 120, sensorBody(box(2, 2)))

		// Not in the plugin's test: a visitor that is older than its gate, which is spawned at tick 30.
		earlyBlock = h.spawn("early-visitor", 0, 140, body(physics.BodyTypeStatic, box(0.5, 0.5)))
	}))

	for tick := range 261 {
		ft := float64(tick)
		h.setPos(visitor, max(visitorStart-ft*visitorSpeed, visitorStop), 20)

		if tick >= sleepStart {
			h.setPos(sleepVisit, max(visitorStart-(ft-sleepStart)*visitorSpeed, visitorStop), 60.5)
		}

		h.tick()

		switch tick {
		case 30:
			staticBlock = h.spawn("static-visitor", 1.5, 40, body(physics.BodyTypeStatic, box(0.5, 0.5)))
			h.spawn("disabled-gate-visitor", 1.5, 80, body(physics.BodyTypeStatic, box(0.5, 0.5)))
			gateB = h.spawn("sensor-b", 1.5, 100, sensorBody(box(2, 2)))
			sitter = h.spawn("gate-sitter", 0, 120, body(physics.BodyTypeStatic, box(0.5, 0.5)))
			lateGate = h.spawn("late-gate", 0, 140, sensorBody(box(2, 2)))
		case 120:
			require.GreaterOrEqual(t, h.countBetween(triggerBegin, doomedGate, sitter), 1)
			require.True(t, h.destroy(doomedGate))
		case 140:
			assert.GreaterOrEqual(t, h.countBetween(triggerEnd, doomedGate, sitter), 1,
				"destroying sensor mid-overlap synthesizes TriggerEnd")
		case 141:
			begins := h.eventsBetween(triggerBegin, faller, fallSensor)
			ends := h.eventsBetween(triggerEnd, faller, fallSensor)

			assert.NotEmpty(t, begins)
			assert.NotEmpty(t, ends)
			assert.Zero(t, h.countBetween(contactBegin, faller, fallSensor))
			assert.Zero(t, h.countBetween(contactEnd, faller, fallSensor))

			if len(begins) > 0 && len(ends) > 0 {
				assert.GreaterOrEqual(t, ends[0].tick, begins[0].tick)
			}
		}
	}

	assert.InDelta(t, -13.5, h.pos(faller).Y, 0.2, "sensor does not block faller")
	assert.GreaterOrEqual(t, h.countBetween(contactBegin, faller, floor), 1)

	gateEvents := h.eventsBetween(triggerBegin, visitor, compound)
	if assert.NotEmpty(t, gateEvents) {
		idx, ok := gateEvents[0].shapeIndexFor(compound)
		assert.True(t, ok)
		assert.Equal(t, 1, idx, "trigger event names sensor slot 1")

		assert.True(t, scenarioSensorSide(gateEvents[0], compound), "the payload marks the gate's shape as the sensor")
		assert.False(t, scenarioSensorSide(gateEvents[0], visitor))
	}

	assert.Zero(t, h.countBetween(contactBegin, visitor, compound))
	assert.GreaterOrEqual(t, h.countBetween(triggerBegin, staticGate, staticBlock), 1)
	assert.GreaterOrEqual(t, h.countBetween(triggerBegin, sleepy, sleepVisit), 1)
	assert.Zero(t, h.countTouching(triggerBegin, offGate))
	assert.Zero(t, h.countBetween(contactBegin, gateA, gateB))

	// The plugin put the sensor first in a trigger payload. The module orders the two shapes by
	// entity whatever they are, so a sensor spawned after its visitor is shape B.
	require.Greater(t, lateGate, earlyBlock, "the gate was spawned after its visitor")

	if lateEvents := h.eventsBetween(triggerBegin, earlyBlock, lateGate); assert.Len(t, lateEvents, 1) {
		payload := lateEvents[0].payload
		assert.Equal(t, earlyBlock, payload.EntityA)
		assert.Equal(t, lateGate, payload.EntityB)
		assert.False(t, payload.SensorA)
		assert.True(t, payload.SensorB)
	}
}

// TestSensorsSeeChains: a sensor that overlaps a static chain or chain loop gets a TriggerBegin
// for it, and the pair is in ActiveContacts, as for an edge, the one-segment shape the chain
// cases are measured against. The filters are honoured: a chain whose mask leaves the sensor out
// is not seen.
func TestSensorsSeeChains(t *testing.T) {
	t.Parallel()

	const (
		sensorCat = uint64(0x4)
		wallCat   = uint64(0x8)
	)

	gate := withFilter(asSensor(box(1, 1)), sensorCat, wallCat, 0)

	for _, tc := range []struct {
		name string
		wall physics.ColliderShape
		// x is where the gate stands: across the wall's line.
		x    float64
		seen bool
	}{
		{"edge", edge(vec(-3, 0), vec(3, 0)), 0, true},
		{"chain", chain(vec(-3, 0), vec(-1, 0), vec(1, 0), vec(3, 0)), 0, true},
		{"chain loop", chainLoop(vec(-2, -2), vec(2, -2), vec(2, 2), vec(-2, 2)), 2, true},
		{"chain filtered out", chain(vec(-3, 0), vec(-1, 0), vec(1, 0), vec(3, 0)), 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			mask := sensorCat
			if !tc.seen {
				mask = wallCat
			}

			h := newWorld(t)
			wall := h.spawn("wall", 0, 0, body(physics.BodyTypeStatic, withFilter(tc.wall, wallCat, mask, 0)))
			sensor := h.spawn("gate", tc.x, 0, body(physics.BodyTypeStatic, gate))

			h.tickN(3)

			if !tc.seen {
				assert.Zero(t, h.countBetween(triggerBegin, wall, sensor))
				assert.Empty(t, h.activePairs())

				return
			}

			begins := h.eventsBetween(triggerBegin, wall, sensor)
			require.Len(t, begins, 1, "one TriggerBegin for the pair")

			slot, ok := begins[0].shapeIndexFor(wall)
			require.True(t, ok)
			assert.Zero(t, slot, "the payload names the wall's slot")
			assert.True(t, scenarioSensorSide(begins[0], sensor))
			assert.False(t, scenarioSensorSide(begins[0], wall))
			assert.Zero(t, h.countBetween(contactBegin, wall, sensor))
			assert.Len(t, h.activePairs(), 1, "the overlap is in ActiveContacts")
		})
	}
}

// TestContacts checks ContactBegin/ContactEnd payloads (entity IDs, shape slots, world-space
// contact point, unit normal, shape filters) and lifecycle (no per-tick re-firing, lift ends,
// bounce begin/end pairs).
func TestContacts(t *testing.T) {
	t.Parallel()

	const (
		// Place the landing pair far from X=0 so world-space ClipPoint (~300) cannot be confused
		// with body-origin-relative AnchorA (~0).
		offsetX    = 300.0
		ballCat    = uint64(0x100)
		floorCat   = uint64(0x200)
		ballGroup  = int32(3)
		floorGroup = int32(-2)
	)

	var floor, ball, liftPad, lifted, bouncePad, bouncer, restPad, rester cardinal.Entity

	h := newWorld(t, withInit(func(h *worldHelper) {
		floor = h.spawn("floor", offsetX, groundY, body(physics.BodyTypeStatic,
			withFilter(box(20, 1), floorCat, maskAll, floorGroup)))
		ball = h.spawn("landing-ball", offsetX, 6.0, body(physics.BodyTypeDynamic,
			withFilter(circle(0.5), ballCat, maskAll, ballGroup)))

		liftPad = h.spawn("lift-pad", offsetX, 19, body(physics.BodyTypeStatic, box(3, 1)))
		liftedBody := body(physics.BodyTypeDynamic, box(0.5, 0.5))
		liftedBody.SleepingAllowed = false
		lifted = h.spawn("lifted-box", offsetX, 26, liftedBody)

		bouncePad = h.spawn("bounce-pad", offsetX, 39, body(physics.BodyTypeStatic, box(3, 1)))
		bouncer = h.spawn("bouncing-ball", offsetX, 48,
			body(physics.BodyTypeDynamic, withRestitution(circle(0.5), 0.75)))

		restPad = h.spawn("rest-pad", offsetX, 59, body(physics.BodyTypeStatic, box(3, 1)))
	}))

	h.tickN(31)
	rester = h.spawn("resting-box", offsetX, 60.55, body(physics.BodyTypeDynamic, box(0.5, 0.5)))

	h.tickN(110)

	begins := h.eventsBetween(contactBegin, ball, floor)
	require.NotEmpty(t, begins, "landing raises ContactBegin")

	ev := begins[0]
	ballIdx, ballOK := ev.shapeIndexFor(ball)
	floorIdx, floorOK := ev.shapeIndexFor(floor)

	assert.True(t, ballOK)
	assert.True(t, floorOK)
	assert.Zero(t, ballIdx)
	assert.Zero(t, floorIdx)
	assert.True(t, ev.payload.HasPoint)
	assert.InDelta(t, 1.0, math.Hypot(ev.payload.Normal.X, ev.payload.Normal.Y), 0.01)
	assert.Less(t, math.Abs(ev.payload.Normal.X), 0.05)
	assert.InDelta(t, offsetX, ev.payload.Point.X, 2.0, "ContactBegin.Point must be in world space")

	// The payload orders its two shapes by entity, and the normal points from shape A to shape B:
	// up when the floor is A, down when the ball is.
	assert.Less(t, ev.payload.EntityA, ev.payload.EntityB)
	assert.False(t, ev.payload.SensorA || ev.payload.SensorB)

	wantNormalY := 1.0
	if ev.payload.EntityA == ball {
		wantNormalY = -1.0
	}

	assert.InDelta(t, wantNormalY, ev.payload.Normal.Y, 0.01)

	if bf, ok := ev.filterFor(ball); assert.True(t, ok) {
		assert.Equal(t, ballCat, bf.CategoryBits)
		assert.Equal(t, maskAll, bf.MaskBits)
		assert.Equal(t, ballGroup, bf.GroupIndex)
	}

	if ff, ok := ev.filterFor(floor); assert.True(t, ok) {
		assert.Equal(t, floorCat, ff.CategoryBits)
		assert.Equal(t, floorGroup, ff.GroupIndex)
	}

	h.tickN(10)
	assert.Equal(t, 1, h.countBetween(contactBegin, lifted, liftPad))
	assert.Zero(t, h.countBetween(contactEnd, lifted, liftPad))
	h.setVel(lifted, 0, 9)

	h.tickN(150)
	assert.GreaterOrEqual(t, h.countBetween(contactEnd, lifted, liftPad), 1)

	bounceBegins := h.countBetween(contactBegin, bouncer, bouncePad)
	bounceEnds := h.countBetween(contactEnd, bouncer, bouncePad)

	assert.GreaterOrEqual(t, bounceBegins, 2)
	assert.GreaterOrEqual(t, bounceEnds, 1)
	assert.LessOrEqual(t, bounceEnds, bounceBegins)

	assert.Equal(t, 1, h.countBetween(contactBegin, rester, restPad))
	assert.Zero(t, h.countBetween(contactEnd, rester, restPad))
	assert.InDelta(t, 60.5, h.pos(rester).Y, 0.1)
}

// TestCompound covers child LocalOffset and LocalRotation, per-slot contact identity, combined
// center of mass, and rotation wrapping to [-pi, pi] on writeback.
func TestCompound(t *testing.T) {
	t.Parallel()

	const (
		lopsidedCOM = 19.0 / 21.0
		spinRate    = 4.0
		tiltAngle   = math.Pi / 4
	)

	var shelf, tilted, dumbbell, targets, dropper, lopsided, evenTop cardinal.Entity

	spinner := func(leftDensity, rightDensity float64) physics.PhysicsBody2D {
		return zeroG(
			atOffset(withDensity(box(0.5, 0.5), leftDensity), -1, 0),
			atOffset(withDensity(box(0.5, 0.5), rightDensity), 1, 0),
		)
	}

	h := newWorld(t, withInit(func(h *worldHelper) {
		shelf = h.spawn("three-part-shelf", 0, 0, body(physics.BodyTypeStatic,
			atOffset(box(0.5, 0.5), -3, 0),
			circle(0.5),
			atOffset(box(0.5, 0.5), 3, 0),
		))
		tilted = h.spawn("tilted-plank", 0, 10, body(physics.BodyTypeStatic,
			rotatedBy(box(2, 0.2), tiltAngle)))

		h.spawn("dumbbell-pad", 0, 19, body(physics.BodyTypeStatic, box(5, 1)))
		dumbbell = h.spawn("dumbbell", 0, 20.6, body(physics.BodyTypeDynamic,
			atOffset(box(0.5, 0.5), -1, 0),
			atOffset(box(0.5, 0.5), 1, 0),
		))

		targets = h.spawn("two-slot-target", 0, 30, body(physics.BodyTypeStatic,
			atOffset(box(0.5, 0.5), -3, 0),
			atOffset(box(0.5, 0.5), 3, 0),
		))
		dropper = h.spawn("slot-1-dropper", 3, 36, body(physics.BodyTypeDynamic, circle(0.5)))

		lopsided = h.spawnSpinning("lopsided-spinner", 0, 40, spinRate, spinner(1, 20))
		evenTop = h.spawnSpinning("even-spinner", 0, 140, spinRate, spinner(10, 10))
	}))

	// Tick 3: child offsets and LocalRotation via narrow-phase raycasts.
	h.tickN(4)

	probeSlot := func(x float64, wantSlot int, wantHit bool) {
		res := h.raycast(x, 2, x, -2, nil)
		hit := res.Hit && res.Entity == shelf
		assert.Equal(t, wantHit, hit, "ray down x=%.2f", x)

		if wantHit && hit {
			assert.Equal(t, wantSlot, res.Shape)
		}
	}
	probeSlot(-3, 0, true)
	probeSlot(0, 1, true)
	probeSlot(3, 2, true)
	probeSlot(-1.5, 0, false)
	probeSlot(1.5, 0, false)

	along := h.raycast(1.2, 13, 1.2, 10.5, nil)
	assert.True(t, along.Hit && along.Entity == tilted)

	flat := h.raycast(1.9, 10.15, 1.9, 9.85, nil)
	assert.False(t, flat.Hit && flat.Entity == tilted)

	mirrored := h.raycast(1.2, 9.5, 1.2, 7, nil)
	assert.False(t, mirrored.Hit && mirrored.Entity == tilted)

	// Tick 30: center of mass. Velocity2D.Linear is the velocity of the centre of mass, so a body
	// spawned turning with no linear velocity turns about its centre of mass, which stays where
	// it is, and the body's origin circles it at the distance the two densities put it. (The old
	// plugin handed the velocity to Box2D as the origin's, which set the centre of mass moving at
	// omega x d, and this test read the distance off that.)
	h.tickN(27)
	v := h.vel(lopsided)
	turned := h.rot(lopsided)
	origin := h.pos(lopsided)
	assert.InDelta(t, lopsidedCOM*(1-math.Cos(turned)), origin.X, 1e-6)
	assert.InDelta(t, 40-lopsidedCOM*math.Sin(turned), origin.Y, 1e-6)
	assert.InDelta(t, 0.0, v.Y, 1e-6)
	assert.InDelta(t, 0.0, v.X, 1e-6)
	assert.InDelta(t, 0.0, h.vel(evenTop).X, 1e-6)
	assert.InDelta(t, 0.0, h.vel(evenTop).Y, 1e-6)
	assert.InDelta(t, spinRate, h.angVel(lopsided), 1e-3)

	// Tick 89: Transform2D.Rotation wrapped to [-pi, pi].
	h.tickN(59)

	spun := spinRate * 90.0 / tickRate
	wrapped := math.Mod(spun+math.Pi, 2*math.Pi) - math.Pi
	gotRot := h.rot(evenTop)
	assert.LessOrEqual(t, math.Abs(gotRot), math.Pi)
	// The body is 5.6e-4 rad short of spinRate*t: Box2D's integrator turns it by atan(w*h) each
	// sub-step, not by w*h.
	assert.InDelta(t, wrapped, gotRot, 1e-3)

	// The angle written back is the angle of the rotation Box2D holds, to rounding.
	rot, hasBody := scenarioBox2DRot(h, evenTop)
	require.True(t, hasBody)
	assert.InDelta(t, math.Atan2(rot.S, rot.C), gotRot, 1e-12)

	// Tick 200: symmetric dumbbell and slot-1 contact identity.
	h.tickN(111)
	assert.InDelta(t, 0.0, h.rot(dumbbell), 0.02)
	assert.InDelta(t, 20.5, h.pos(dumbbell).Y, 0.1)
	assert.InDelta(t, 0.0, h.pos(dumbbell).X, 0.1)

	hits := h.eventsBetween(contactBegin, dropper, targets)
	if assert.NotEmpty(t, hits) {
		idx, ok := hits[0].shapeIndexFor(targets)
		assert.True(t, ok)
		assert.Equal(t, 1, idx)

		dropperIdx, _ := hits[0].shapeIndexFor(dropper)
		assert.Zero(t, dropperIdx)
	}

	assert.InDelta(t, 31.0, h.pos(dropper).Y, 0.15)
}
