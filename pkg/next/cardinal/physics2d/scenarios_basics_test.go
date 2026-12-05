package physics2d_test

import (
	"math"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/pkg/next/cardinal"
	physics "github.com/argus-labs/world-engine/pkg/next/cardinal/physics2d"
)

// TestDefaults pins Box2D-compatible defaults across NewPhysicsBody2D, bare struct literals,
// Validate, and live simulation.
func TestDefaults(t *testing.T) {
	t.Parallel()

	var constructed, literal cardinal.Entity

	h := newWorld(t, withInit(func(h *worldHelper) {
		constructed = h.spawn("constructed", -6, 20, body(physics.BodyTypeDynamic, circle(0.5)))
		literal = h.spawn("struct-literal", 0, 20, physics.PhysicsBody2D{
			BodyType: physics.BodyTypeDynamic,
			Shapes:   cardinal.ListOf(circle(0.5)),
		})
	}))

	// Constructor defaults.
	pb := physics.NewPhysicsBody2D(physics.BodyTypeDynamic, circle(1))
	assert.True(t, pb.Active)
	assert.True(t, pb.Awake)
	assert.True(t, pb.SleepingAllowed)
	assert.InDelta(t, 1.0, pb.GravityScale, 0)
	assert.False(t, pb.Bullet)
	assert.False(t, pb.FixedRotation)
	assert.Zero(t, pb.LinearDamping)
	assert.Zero(t, pb.AngularDamping)
	assert.Equal(t, 1, pb.Shapes.Len())

	for _, kind := range []physics.BodyType{
		physics.BodyTypeStatic, physics.BodyTypeDynamic,
		physics.BodyTypeKinematic, physics.BodyTypeManual,
	} {
		assert.Equal(t, kind, physics.NewPhysicsBody2D(kind, circle(1)).BodyType)
	}

	// Zero-value trap.
	var zero physics.PhysicsBody2D
	assert.False(t, zero.Active)
	assert.False(t, zero.Awake)
	assert.False(t, zero.SleepingAllowed)
	assert.Zero(t, zero.GravityScale)

	// Validation rules (including negative damping and mixed unused geometry), then the ones the
	// module added.
	checkDefaultsValidation(t)
	checkDefaultsStricterValidation(t)

	// Runtime simulation: the constructed body falls; the bare literal is inactive and stays put.
	h.tickN(91)
	assert.Less(t, h.pos(constructed).Y, 12.0)
	assert.InDelta(t, 20.0, h.pos(literal).Y, 1e-9)
	assert.InDelta(t, 0.0, h.vel(literal).Y, 1e-9)

	// An entity the module refuses stays put as well. The literal is not one: it has a body, and
	// the body is inactive.
	hasBody, rejected := scenarioBodyState(h, literal)
	assert.True(t, hasBody)
	assert.Empty(t, rejected)
}

func checkDefaultsValidation(t *testing.T) {
	t.Helper()

	valid := physics.NewPhysicsBody2D(physics.BodyTypeDynamic, circle(1))
	require.NoError(t, valid.Validate())
	require.Error(t, physics.NewPhysicsBody2D(physics.BodyTypeDynamic).Validate())
	require.Error(t, physics.NewPhysicsBody2D(physics.BodyType(0), circle(1)).Validate())
	require.Error(t, physics.NewPhysicsBody2D(physics.BodyType(99), circle(1)).Validate())

	nanG := valid
	nanG.GravityScale = math.NaN()
	require.Error(t, nanG.Validate())

	infDamp := valid
	infDamp.LinearDamping = math.Inf(1)
	require.Error(t, infDamp.Validate())

	negDamp := valid
	negDamp.LinearDamping = -0.1
	require.Error(t, negDamp.Validate())

	negAng := valid
	negAng.AngularDamping = -60.0
	require.Error(t, negAng.Validate())

	require.Error(t, physics.NewPhysicsBody2D(physics.BodyTypeDynamic, physics.ColliderShape{}).Validate())
	require.Error(t, physics.NewPhysicsBody2D(physics.BodyTypeDynamic,
		physics.ColliderShape{ShapeType: physics.ShapeType(99), Radius: 1}).Validate())
	require.Error(t, physics.NewPhysicsBody2D(physics.BodyTypeDynamic, circle(math.NaN())).Validate())

	nanOff := circle(1)
	nanOff.LocalOffset = vec(math.NaN(), 0)
	require.Error(t, physics.NewPhysicsBody2D(physics.BodyTypeDynamic, nanOff).Validate())

	require.NoError(t, physics.Transform2D{Position: vec(1, 2), Rotation: 0.5}.Validate())
	require.Error(t, physics.Transform2D{Position: vec(math.NaN(), 0)}.Validate())
	require.Error(t, physics.Transform2D{Rotation: math.Inf(-1)}.Validate())

	require.NoError(t, physics.Velocity2D{Linear: vec(1, 2), Angular: 3}.Validate())
	require.Error(t, physics.Velocity2D{Linear: vec(0, math.NaN())}.Validate())
	require.Error(t, physics.Velocity2D{Angular: math.NaN()}.Validate())

	mixed := circle(1)
	mixed.HalfExtents = vec(5, 5)
	require.NoError(t, physics.NewPhysicsBody2D(physics.BodyTypeDynamic, mixed).Validate())
}

// checkDefaultsStricterValidation pins what Validate refuses in the module and the plugin let
// through. Validate is the module's only guard: whatever passes it is handed to Box2D, which
// asserts on these and has its asserts compiled out. Each case changes one field of a shape that
// validates.
func checkDefaultsStricterValidation(t *testing.T) {
	t.Helper()

	for _, kind := range []physics.ShapeType{
		physics.ShapeTypeCircle, physics.ShapeTypeBox, physics.ShapeTypeConvexPolygon,
		physics.ShapeTypeStaticChain, physics.ShapeTypeStaticChainLoop,
		physics.ShapeTypeEdge, physics.ShapeTypeCapsule,
	} {
		require.NoError(t, sampleShape(kind).Validate(), "sample shape of type %d", kind)
	}

	const beyond = physics.MaxCoordinate + 1

	rejected := []struct {
		name  string
		shape physics.ColliderShape
	}{
		{"negative friction", withFriction(circle(1), -0.1)},
		{"negative restitution", withRestitution(circle(1), -0.1)},
		{"negative density", withDensity(circle(1), -1)},
		{"circle of radius zero", circle(0)},
		{"circle of negative radius", circle(-1)},
		{"capsule of radius zero", capsule(vec(0, -0.5), vec(0, 0.5), 0)},
		{"box of zero width", box(0, 0.5)},
		{"box of negative height", box(0.5, -0.5)},
		{"polygon of two vertices", polygon(vec(-0.5, -0.5), vec(0.5, -0.5))},
		{"polygon with no hull", polygon(vec(-1, 0), vec(0, 0), vec(1, 0))},
		{"chain of three points", chain(vec(-1, 0), vec(0, 0.2), vec(1, 0))},
		{"chain loop of three points", chainLoop(vec(-1, -1), vec(1, -1), vec(0, 1))},
		{"edge of no length", edge(vec(1, 0), vec(1, 0))},
		{"offset beyond MaxCoordinate", atOffset(circle(1), 0, -beyond)},
		{"vertex beyond MaxCoordinate", polygon(vec(-0.5, -0.5), vec(0.5, -0.5), vec(0, beyond))},
		{"chain point beyond MaxCoordinate", chain(vec(-1, 0), vec(-0.3, 0.2), vec(0.3, 0.2), vec(beyond, 0))},
		{"edge point beyond MaxCoordinate", edge(vec(-1, 0), vec(-beyond, 0))},
		{"capsule center beyond MaxCoordinate", capsule(vec(0, -0.5), vec(0, beyond), 0.3)},
	}
	for _, c := range rejected {
		require.Error(t, c.shape.Validate(), c.name)
		require.Error(t, physics.NewPhysicsBody2D(physics.BodyTypeDynamic, c.shape).Validate(), c.name)
	}

	// A position is bounded like a point of a shape; the bound itself is allowed.
	edgeOfWorld := physics.Transform2D{Position: vec(physics.MaxCoordinate, -physics.MaxCoordinate)}
	require.NoError(t, edgeOfWorld.Validate())
	require.Error(t, physics.Transform2D{Position: vec(beyond, 0)}.Validate())
	require.Error(t, physics.Transform2D{Position: vec(0, -beyond)}.Validate())
}

// TestShapes exercises all seven ColliderShape kinds end to end: each reaches Box2D (verified via
// narrow-phase OverlapAABB) and collides at the support height implied by its geometry.
func TestShapes(t *testing.T) {
	t.Parallel()

	const dropY = 8.0

	var (
		floor, ball, crate, wedge, pill          cardinal.Entity
		chainRail, chainBall, edgeRail, edgeBall cardinal.Entity
		loop, loopBall, capRail, capRailBall     cardinal.Entity
	)

	h := newWorld(t, withInit(func(h *worldHelper) {
		floor = h.spawn("floor", 0, groundY, ground(60))

		ball = h.spawn("circle", -24, dropY, body(physics.BodyTypeDynamic, circle(0.5)))
		crate = h.spawn("box", -18, dropY, body(physics.BodyTypeDynamic, box(0.5, 0.5)))
		wedge = h.spawn("convex-polygon", -12, dropY,
			body(physics.BodyTypeDynamic, polygon(vec(-0.5, -0.5), vec(0.5, -0.5), vec(0, 0.5))))
		pill = h.spawn("capsule", -6, dropY,
			body(physics.BodyTypeDynamic, capsule(vec(-0.5, 0), vec(0.5, 0), 0.3)))

		// Open chain rail at y=3 (right-to-left winding gives upward-facing normal).
		chainRail = h.spawn("chain-rail", 8, 3,
			body(physics.BodyTypeStatic, chain(vec(3, 0), vec(1, 0), vec(-1, 0), vec(-3, 0))))
		chainBall = h.spawn("chain-ball", 8, 9, body(physics.BodyTypeDynamic, circle(0.3)))

		edgeRail = h.spawn("edge-rail", 16, 3, body(physics.BodyTypeStatic, edge(vec(-3, 0), vec(3, 0))))
		edgeBall = h.spawn("edge-ball", 16, 9, body(physics.BodyTypeDynamic, circle(0.3)))

		// Closed 6x6 loop centered at (26, 4) -> floor at y=1.
		loop = h.spawn("chain-loop", 26, 4,
			body(physics.BodyTypeStatic, chainLoop(vec(-3, -3), vec(-3, 3), vec(3, 3), vec(3, -3))))
		loopBall = h.spawn("loop-ball", 26, 6, body(physics.BodyTypeDynamic, circle(0.3)))

		capRail = h.spawn("capsule-rail", 34, 3,
			body(physics.BodyTypeStatic, capsule(vec(-2, 0), vec(2, 0), 0.5)))
		capRailBall = h.spawn("capsule-rail-ball", 34, 9, body(physics.BodyTypeDynamic, circle(0.3)))
	}))

	h.tickN(4)

	present := []struct {
		id                     cardinal.Entity
		name                   string
		minX, minY, maxX, maxY float64
	}{
		{floor, "box (static floor)", -5, -2, 5, 0},
		{ball, "circle", -25, dropY - 1, -23, dropY + 1},
		{crate, "box (dynamic)", -19, dropY - 1, -17, dropY + 1},
		{wedge, "convex polygon", -13, dropY - 1, -11, dropY + 1},
		{pill, "capsule (dynamic)", -7, dropY - 1, -5, dropY + 1},
		{chainRail, "static chain", 6, 2.5, 10, 3.5},
		{edgeRail, "edge", 14, 2.5, 18, 3.5},
		{loop, "chain loop", 22, 0.5, 30, 7.5},
		{capRail, "capsule (static)", 32, 2.5, 36, 3.5},
	}
	for _, p := range present {
		hits := h.overlapAABB(p.minX, p.minY, p.maxX, p.maxY, nil)
		assert.True(t, overlapHits(hits, p.id), "shape reaches Box2D: %s", p.name)
	}

	h.tickN(167)

	rest := []struct {
		id           cardinal.Entity
		name         string
		wantY, wantX float64
	}{
		{ball, "circle rests on its radius", 0.5, -24},
		{crate, "box rests on its half-height", 0.5, -18},
		{wedge, "convex polygon rests on its base", 0.5, -12},
		{pill, "capsule rests on its radius", 0.3, -6},
		{chainBall, "ball rests on open chain", 3.3, 8},
		{edgeBall, "ball rests on edge", 3.3, 16},
		{loopBall, "ball rests on loop floor", 1.3, 26},
		{capRailBall, "ball rests on static capsule", 3.8, 34},
	}
	for _, r := range rest {
		pos := h.pos(r.id)
		assert.InDelta(t, r.wantY, pos.Y, 0.15, r.name)
		assert.InDelta(t, r.wantX, pos.X, 0.35, "%s sideways drift", r.name)
		assert.Less(t, h.speed(r.id), 0.2, "%s at rest", r.name)
	}

	assert.Greater(t, h.pos(loopBall).Y, 0.9, "chain loop keeps ball inside")

	statics := []struct {
		id           cardinal.Entity
		name         string
		wantX, wantY float64
	}{
		{floor, "static floor", 0, groundY},
		{chainRail, "static chain rail", 8, 3},
		{edgeRail, "static edge rail", 16, 3},
		{loop, "static chain loop", 26, 4},
		{capRail, "static capsule rail", 34, 3},
	}
	for _, st := range statics {
		pos := h.pos(st.id)
		assert.InDelta(t, st.wantX, pos.X, 1e-9, "%s X", st.name)
		assert.InDelta(t, st.wantY, pos.Y, 1e-9, "%s Y", st.name)
	}
}

// TestBodyTypes exercises static, dynamic, kinematic, and manual body kinds and their writeback,
// collision, and sleep-waking contracts.
func TestBodyTypes(t *testing.T) {
	t.Parallel()

	const (
		manualPoseStartX = 14.0
		manualPoseStep   = 0.02
		manualPoseTicks  = 120

		sweeperStartX = 26.0
		sweeperStopX  = 20.6
		dozerStartX   = 50.0
		dozerStopX    = 44.6
		ghostStartX   = 41.0
		ghostStopX    = 31.0
		manualSpeed   = 0.05
	)

	var (
		staticBox, dynamicBox, kinematic, pusher, pushed cardinal.Entity
		manualPose, sweeper, sweepBall, dozer, sleeper   cardinal.Entity
		wall, ghost                                      cardinal.Entity
	)

	h := newWorld(t, withInit(func(h *worldHelper) {
		h.spawn("floor", 0, groundY, ground(60))
		staticBox = h.spawn("static-box", -20, 2, body(physics.BodyTypeStatic, box(0.5, 0.5)))
		dynamicBox = h.spawn("dynamic-box", -14, 8, body(physics.BodyTypeDynamic, box(0.5, 0.5)))
		kinematic = h.spawnMoving("kinematic-mover", -6, 5, 0.5, 0,
			body(physics.BodyTypeKinematic, box(0.5, 0.5)))
		pusher = h.spawnMoving("kinematic-pusher", 2, 1, 1, 0,
			body(physics.BodyTypeKinematic, box(0.5, 1)))
		pushed = h.spawn("pushed-box", 6, 0.5,
			body(physics.BodyTypeDynamic, withFriction(box(0.5, 0.5), 0.1)))
		manualPose = h.spawnMoving("manual-pose", manualPoseStartX, 5, 7, -3,
			body(physics.BodyTypeManual, box(0.5, 0.5)))

		awakeTarget := body(physics.BodyTypeDynamic, circle(0.5))
		awakeTarget.SleepingAllowed = false
		sweepBall = h.spawn("sweep-target-awake", 20, 0.5, awakeTarget)
		sweeper = h.spawn("manual-sweeper", sweeperStartX, 0.5,
			body(physics.BodyTypeManual, box(0.5, 0.5)))

		sleeper = h.spawn("sweep-target-asleep", 44, 0.5, body(physics.BodyTypeDynamic, circle(0.5)))
		dozer = h.spawn("manual-dozer", dozerStartX, 0.5, body(physics.BodyTypeManual, box(0.5, 0.5)))

		wall = h.spawn("static-wall", 35, 1.5, body(physics.BodyTypeStatic, box(0.2, 2)))
		ghost = h.spawn("manual-ghost", ghostStartX, 1.5, body(physics.BodyTypeManual, box(0.5, 0.5)))
	}))

	driveManual := func(tick int) {
		ft := float64(tick)
		h.setPos(manualPose, manualPoseStartX+min(ft, manualPoseTicks)*manualPoseStep, 5)
		h.setPos(sweeper, max(sweeperStartX-ft*manualSpeed, sweeperStopX), 0.5)
		h.setPos(dozer, max(dozerStartX-ft*manualSpeed, dozerStopX), 0.5)
		h.setPos(ghost, max(ghostStartX-ft*manualSpeed, ghostStopX), 1.5)
	}

	for tick := range 301 {
		driveManual(tick)
		h.tick()

		switch tick {
		case 10:
			// Setting a velocity on a static body proves writeback skips static bodies.
			h.setVel(staticBox, 5, 5)
		case 120:
			pos := h.pos(kinematic)
			assert.InDelta(t, -5.0, pos.X, 0.02, "kinematic integrates velocity")
			assert.InDelta(t, 5.0, pos.Y, 1e-6, "kinematic ignores gravity")
			assert.InDelta(t, 0.5, h.vel(kinematic).X, 1e-6)
			assert.InDelta(t, 0.0, h.vel(kinematic).Y, 1e-6)
		case 200:
			assert.InDelta(t, 0.5, h.pos(dynamicBox).Y, 0.15, "dynamic rests on floor")
			assert.Less(t, h.speed(dynamicBox), 0.2)
			assert.InDelta(t, -20.0, h.pos(staticBox).X, 1e-9)
			assert.InDelta(t, 2.0, h.pos(staticBox).Y, 1e-9)
			assert.InDelta(t, 5.0, h.vel(staticBox).X, 1e-9)
			assert.InDelta(t, 5.0, h.vel(staticBox).Y, 1e-9)
		case 300:
			assert.InDelta(t, 7.0, h.pos(pusher).X, 0.05)
			assert.Greater(t, h.pos(pushed).X, 7.0, "kinematic pushes dynamic")
			assert.GreaterOrEqual(t, h.countBetween(contactBegin, pusher, pushed), 1)

			wantX := manualPoseStartX + manualPoseTicks*manualPoseStep
			assert.InDelta(t, wantX, h.pos(manualPose).X, 1e-9)
			assert.InDelta(t, 5.0, h.pos(manualPose).Y, 1e-9)
			assert.InDelta(t, 7.0, h.vel(manualPose).X, 1e-9)
			assert.InDelta(t, -3.0, h.vel(manualPose).Y, 1e-9)
			assert.InDelta(t, 0.0, h.rot(manualPose), 1e-9)

			assert.GreaterOrEqual(t, h.countBetween(contactBegin, sweeper, sweepBall), 1)
			assert.Less(t, h.pos(sweepBall).X, 19.9)

			assert.GreaterOrEqual(t, h.countBetween(contactBegin, dozer, sleeper), 1,
				"manual wakes sleeping dynamic body it drives into")
			assert.Less(t, h.pos(sleeper).X, 43.9)

			assert.Zero(t, h.countBetween(contactBegin, ghost, wall), "manual raises no static contact")
			assert.InDelta(t, ghostStopX, h.pos(ghost).X, 1e-9)
			assert.InDelta(t, 35.0, h.pos(wall).X, 1e-9)
			assert.InDelta(t, 1.5, h.pos(wall).Y, 1e-9)
		}
	}
}

// TestFlags checks Active, Awake, SleepingAllowed, Bullet (CCD), FixedRotation, GravityScale,
// LinearDamping, AngularDamping, the 400 m/s speed clamp, and teleport + explicit same-tick sleep.
func TestFlags(t *testing.T) {
	t.Parallel()

	const (
		spawnY      = 15.0
		bulletSpeed = 300.0
		bulletWallX = 20.0
		staticPairY = 200.0
		bulletPairY = 210.0
		plainPairY  = 220.0
	)

	var (
		inactive, asleep, forcedAwake, teleSleep       cardinal.Entity
		gravity0, gravity1, gravity2, gravityUp        cardinal.Entity
		staticWall, staticShot, bulletWall, bullet     cardinal.Entity
		plainWall, notBullet, spinLocked, spinFree     cardinal.Entity
		damped, undamped, spinDamped, spinKeeps, speed cardinal.Entity
	)

	thinWall := func(kind physics.BodyType) physics.PhysicsBody2D {
		pb := body(kind, box(0.02, 1))
		pb.GravityScale = 0
		pb.SleepingAllowed = false

		return pb
	}

	h := newWorld(t, withInit(func(h *worldHelper) {
		h.spawn("floor", 0, groundY, ground(60))

		inact := body(physics.BodyTypeDynamic, circle(0.5))
		inact.Active = false
		inactive = h.spawn("inactive", -26, spawnY, inact)

		slp := body(physics.BodyTypeDynamic, circle(0.5))
		slp.Awake = false
		asleep = h.spawn("asleep", -20, spawnY, slp)

		forced := body(physics.BodyTypeDynamic, circle(0.5))
		forced.Awake = false
		forced.SleepingAllowed = false
		forcedAwake = h.spawn("sleep-disabled", -14, spawnY, forced)

		teleSleep = h.spawn("teleport-sleep", -29, spawnY, body(physics.BodyTypeDynamic, circle(0.5)))

		gravity0 = h.spawn("gravity-scale-0", -8, spawnY, zeroG(circle(0.5)))
		gravity1 = h.spawn("gravity-scale-1", -2, spawnY, body(physics.BodyTypeDynamic, circle(0.5)))

		g2 := body(physics.BodyTypeDynamic, circle(0.5))
		g2.GravityScale = 2
		gravity2 = h.spawn("gravity-scale-2", 4, spawnY, g2)

		gUp := body(physics.BodyTypeDynamic, circle(0.5))
		gUp.GravityScale = -1
		gravityUp = h.spawn("gravity-scale-negative", 10, spawnY, gUp)

		staticWall = h.spawn("static-wall", bulletWallX, staticPairY,
			body(physics.BodyTypeStatic, box(0.02, 1)))
		staticShot = h.spawnMoving("shot-at-static-wall", 10, staticPairY, bulletSpeed, 0,
			zeroG(circle(0.25)))

		bulletWall = h.spawn("kinematic-wall-vs-bullet", bulletWallX, bulletPairY,
			thinWall(physics.BodyTypeKinematic))
		bul := zeroG(circle(0.25))
		bul.Bullet = true
		bullet = h.spawnMoving("bullet", 10, bulletPairY, bulletSpeed, 0, bul)

		plainWall = h.spawn("kinematic-wall-vs-plain", bulletWallX, plainPairY,
			thinWall(physics.BodyTypeKinematic))
		notBullet = h.spawnMoving("not-bullet", 10, plainPairY, bulletSpeed, 0, zeroG(circle(0.25)))

		locked := zeroG(box(0.5, 0.5))
		locked.FixedRotation = true
		spinLocked = h.spawnSpinning("rotation-locked", 16, 60, 5, locked)
		spinFree = h.spawnSpinning("rotation-free", 20, 64, 5, zeroG(box(0.5, 0.5)))

		dmp := zeroG(circle(0.5))
		dmp.LinearDamping = 0.5
		damped = h.spawnMoving("linear-damped", 26, 20, 5, 0, dmp)
		undamped = h.spawnMoving("linear-undamped", 26, 24, 5, 0, zeroG(circle(0.5)))

		spDmp := zeroG(circle(0.5))
		spDmp.AngularDamping = 1.0
		spinDamped = h.spawnSpinning("angular-damped", 34, 50, 10, spDmp)
		spinKeeps = h.spawnSpinning("angular-undamped", 34, 54, 10, zeroG(circle(0.5)))

		speed = h.spawnMoving("overspeed", 0, 300, 1000, 0, zeroG(circle(0.25)))
	}))

	// Tick 3: 400 m/s world linear speed clamp.
	h.tickN(4)
	assert.InDelta(t, 400.0, h.speed(speed), 1.0, "Box2D clamps speed to 400 m/s")
	h.setVel(speed, 0, 0)

	// Tick 6: CCD vs static and kinematic walls.
	h.tickN(3)
	assert.Less(t, h.pos(staticShot).X, bulletWallX, "fast body does not tunnel static wall")
	assert.GreaterOrEqual(t, h.countBetween(contactBegin, staticShot, staticWall), 1)
	assert.Less(t, h.pos(bullet).X, bulletWallX, "Bullet=true stops at thin kinematic wall")
	assert.GreaterOrEqual(t, h.countBetween(contactBegin, bullet, bulletWall), 1)
	t.Logf("CCD control: Bullet=false x=%.2f (wall at %.0f, plainWall=%v), Bullet=true x=%.2f",
		h.pos(notBullet).X, bulletWallX, plainWall, h.pos(bullet).X)
	h.setVel(staticShot, 0, 0)
	h.setVel(bullet, 0, 0)
	h.setVel(notBullet, 0, 0)

	// Tick 30: gravity scales.
	h.tickN(24)
	fell1 := spawnY - h.pos(gravity1).Y
	fell2 := spawnY - h.pos(gravity2).Y
	rose := h.pos(gravityUp).Y - spawnY
	assert.InDelta(t, spawnY, h.pos(gravity0).Y, 1e-9)
	assert.InDelta(t, 0.0, h.vel(gravity0).Y, 1e-9)
	assert.Greater(t, fell1, 1.0)
	assert.InDelta(t, 2.0, fell2/fell1, 0.02)
	assert.InDelta(t, 1.0, rose/fell1, 0.02)

	// Tick 40: Active=false and Awake=false before runtime flip.
	h.tickN(10)
	assert.InDelta(t, spawnY, h.pos(inactive).Y, 1e-9)
	assert.InDelta(t, spawnY, h.pos(asleep).Y, 1e-9)
	assert.Less(t, h.pos(forcedAwake).Y, spawnY-1.0)

	// Tick 60: enable inactive and wake asleep.
	h.tickN(20)
	h.editBody(inactive, func(pb *physics.PhysicsBody2D) { pb.Active = true })
	h.editBody(asleep, func(pb *physics.PhysicsBody2D) { pb.Awake = true })

	// Tick 62: teleport + same-tick explicit Awake=false must stay asleep.
	h.tickN(2)
	h.setPos(teleSleep, -29, 18)
	h.editBody(teleSleep, func(pb *physics.PhysicsBody2D) { pb.Awake = false })

	// Tick 102: verify stayed asleep, then re-wake.
	h.tickN(40)
	assert.InDelta(t, -29.0, h.pos(teleSleep).X, 1e-9)
	assert.InDelta(t, 18.0, h.pos(teleSleep).Y, 1e-9)
	assert.False(t, h.body(teleSleep).Awake, "awake mirror preserves explicit sleep")
	h.editBody(teleSleep, func(pb *physics.PhysicsBody2D) { pb.Awake = true })

	// Tick 120: flipped flags fell, FixedRotation and damping checks.
	h.tickN(18)
	assert.Less(t, h.pos(inactive).Y, spawnY-1.0)
	assert.Less(t, h.pos(asleep).Y, spawnY-1.0)
	assert.InDelta(t, 0.0, h.rot(spinLocked), 1e-9)
	assert.InDelta(t, 0.0, h.angVel(spinLocked), 1e-9)
	assert.Greater(t, math.Abs(h.angVel(spinFree)), 4.0)
	assert.Greater(t, math.Abs(h.rot(spinFree)), 0.1)

	dampedSpeed, freeSpeed := h.speed(damped), h.speed(undamped)
	assert.InDelta(t, 5.0, freeSpeed, 1e-3)
	assert.Less(t, dampedSpeed, freeSpeed-0.5)
	assert.Less(t, h.pos(damped).X, h.pos(undamped).X-0.5)

	dampedSpin, freeSpin := math.Abs(h.angVel(spinDamped)), math.Abs(h.angVel(spinKeeps))
	assert.InDelta(t, 10.0, freeSpin, 1e-3)
	assert.Less(t, dampedSpin, freeSpin-1.0)

	// Tick 142: re-woken teleport target falls.
	h.tickN(22)
	assert.Less(t, h.pos(teleSleep).Y, 17.0)

	// Tick 200: final resting positions.
	h.tickN(58)

	for _, id := range []cardinal.Entity{inactive, asleep, forcedAwake, gravity1} {
		assert.InDelta(t, 0.5, h.pos(id).Y, 0.15, "body %s rests on floor", h.label(id))
	}

	assert.Greater(t, h.pos(gravityUp).Y, spawnY+5)
	assert.InDelta(t, spawnY, h.pos(gravity0).Y, 1e-9)
}
