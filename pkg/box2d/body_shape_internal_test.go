// Tests for the float64 port of Box2D v3.2.0 src/body.c and src/shape.c:
// body/shape lifecycle, mass properties, transforms and broad-phase proxy
// bookkeeping. Internal package tests because they inspect solver set
// membership and shape internals directly.

package box2d

import (
	"testing"

	tassert "github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCreateManyBodiesMixedTypes(t *testing.T) {
	def := DefaultWorldDef()

	w := NewWorld(&def)
	defer w.Destroy()

	bodyDef := DefaultBodyDef()
	shapeDef := DefaultShapeDef()

	circle := Circle{Center: Vec2Zero, Radius: 0.5}
	box := MakeBox(0.5, 0.5)
	capsule := Capsule{Center1: Vec2{X: -0.5, Y: 0.0}, Center2: Vec2{X: 0.5, Y: 0.0}, Radius: 0.25}
	segment := Segment{Point1: Vec2{X: -1.0, Y: 0.0}, Point2: Vec2{X: 1.0, Y: 0.0}}

	ids := make([]BodyID, 0, 100)
	shapeIDs := make([]ShapeID, 0, 100)

	for i := range 100 {
		switch i % 3 {
		case 0:
			bodyDef.Type = StaticBody
		case 1:
			bodyDef.Type = KinematicBody
		default:
			bodyDef.Type = DynamicBody
		}

		bodyDef.Position = Vec2{X: float64(i), Y: 0.0}

		id := w.CreateBody(&bodyDef)
		require.True(t, w.IsBodyValid(id))
		tassert.Equal(t, bodyDef.Type, w.BodyType(id))

		var sid ShapeID

		switch i % 4 {
		case 0:
			sid = w.CreateCircleShape(id, &shapeDef, &circle)
		case 1:
			sid = w.CreatePolygonShape(id, &shapeDef, &box)
		case 2:
			sid = w.CreateCapsuleShape(id, &shapeDef, &capsule)
		default:
			sid = w.CreateSegmentShape(id, &shapeDef, &segment)
		}

		require.True(t, w.IsShapeValid(sid))
		tassert.Equal(t, id, w.ShapeBody(sid))

		ids = append(ids, id)
		shapeIDs = append(shapeIDs, sid)
	}

	counters := w.Counters()
	tassert.Equal(t, 100, counters.BodyCount)
	tassert.Equal(t, 100, counters.ShapeCount)

	// Per-set membership: static bodies in static set, dynamic/kinematic
	// awake bodies in the awake set. The set's sim points back at the body.
	for i, id := range ids {
		b := w.getBodyFullID(id)
		if i%3 == 0 {
			tassert.Equal(t, staticSet, b.setIndex, "body %d", i)
		} else {
			tassert.Equal(t, awakeSet, b.setIndex, "body %d", i)
		}

		set := &w.solverSets[b.setIndex]
		tassert.Equal(t, b.id, set.bodySims[b.localIndex].bodyID, "body %d", i)
	}

	// Awake set has one state per sim.
	awake := &w.solverSets[awakeSet]
	tassert.Len(t, awake.bodyStates, len(awake.bodySims))

	// Shape list getters.
	buffer := make([]ShapeID, 4)

	for i, id := range ids {
		tassert.Equal(t, 1, w.BodyShapeCount(id))
		n := w.BodyShapes(id, buffer)
		require.Equal(t, 1, n)
		tassert.Equal(t, shapeIDs[i], buffer[0])
	}
}

func TestBodyGenerationBumpOnRecreate(t *testing.T) {
	def := DefaultWorldDef()

	w := NewWorld(&def)
	defer w.Destroy()

	bodyDef := DefaultBodyDef()
	bodyDef.Type = DynamicBody
	stale := w.CreateBody(&bodyDef)
	require.True(t, w.IsBodyValid(stale))

	w.DestroyBody(stale)
	tassert.False(t, w.IsBodyValid(stale))

	// The id pool recycles the slot LIFO, so the fresh body reuses index1
	// with a bumped generation.
	fresh := w.CreateBody(&bodyDef)
	require.True(t, w.IsBodyValid(fresh))
	tassert.Equal(t, stale.index1, fresh.index1)
	tassert.Equal(t, stale.generation+1, fresh.generation)
	tassert.False(t, w.IsBodyValid(stale))
}

func TestShapeGenerationBumpOnRecreate(t *testing.T) {
	def := DefaultWorldDef()

	w := NewWorld(&def)
	defer w.Destroy()

	bodyDef := DefaultBodyDef()
	bodyDef.Type = DynamicBody
	id := w.CreateBody(&bodyDef)

	shapeDef := DefaultShapeDef()
	circle := Circle{Center: Vec2Zero, Radius: 0.5}
	stale := w.CreateCircleShape(id, &shapeDef, &circle)
	require.True(t, w.IsShapeValid(stale))

	w.DestroyShape(stale, true)
	tassert.False(t, w.IsShapeValid(stale))

	fresh := w.CreateCircleShape(id, &shapeDef, &circle)
	require.True(t, w.IsShapeValid(fresh))
	tassert.Equal(t, stale.index1, fresh.index1)
	tassert.Equal(t, stale.generation+1, fresh.generation)
	tassert.False(t, w.IsShapeValid(stale))
}

func TestBodyMassFromShapes(t *testing.T) {
	def := DefaultWorldDef()

	w := NewWorld(&def)
	defer w.Destroy()

	bodyDef := DefaultBodyDef()
	bodyDef.Type = DynamicBody
	id := w.CreateBody(&bodyDef)

	shapeDef := DefaultShapeDef()
	shapeDef.Density = 2.0

	circle := Circle{Center: Vec2Zero, Radius: 1.0}
	w.CreateCircleShape(id, &shapeDef, &circle)

	// Circle mass: density * pi * r^2.
	expectedCircleMass := 2.0 * Pi * 1.0
	tassert.InDelta(t, expectedCircleMass, w.BodyMass(id), 1e-12)

	// Add a 1x1 box: mass = density * area = 2 * 1.
	box := MakeBox(0.5, 0.5)
	w.CreatePolygonShape(id, &shapeDef, &box)

	expectedTotal := expectedCircleMass + 2.0
	tassert.InDelta(t, expectedTotal, w.BodyMass(id), 1e-12)

	// Mass equals the sum of the shape masses.
	sum := 0.0
	b := w.getBodyFullID(id)

	shapeID := b.headShapeID
	for shapeID != NullIndex {
		s := &w.shapes[shapeID]
		sum += computeShapeMass(s).Mass
		shapeID = s.nextShapeID
	}

	tassert.InDelta(t, sum, w.BodyMass(id), 1e-12)
}

func TestBodyCenterOfMassTwoOffsetShapes(t *testing.T) {
	def := DefaultWorldDef()

	w := NewWorld(&def)
	defer w.Destroy()

	bodyDef := DefaultBodyDef()
	bodyDef.Type = DynamicBody
	bodyDef.Position = Vec2{X: 5.0, Y: -3.0}
	id := w.CreateBody(&bodyDef)

	shapeDef := DefaultShapeDef()
	shapeDef.Density = 1.0

	// Two unit circles at local (0,0) and (2,0): equal masses, so the local
	// center of mass is exactly (1, 0).
	c1 := Circle{Center: Vec2Zero, Radius: 1.0}
	c2 := Circle{Center: Vec2{X: 2.0, Y: 0.0}, Radius: 1.0}

	w.CreateCircleShape(id, &shapeDef, &c1)
	w.CreateCircleShape(id, &shapeDef, &c2)

	b := w.getBodyFullID(id)
	bSim := w.getBodySim(b)
	localCenter := bSim.localCenter
	tassert.InDelta(t, 1.0, localCenter.X, 1e-12)
	tassert.InDelta(t, 0.0, localCenter.Y, 1e-12)

	worldCenter := bSim.center
	tassert.InDelta(t, 6.0, worldCenter.X, 1e-12)
	tassert.InDelta(t, -3.0, worldCenter.Y, 1e-12)

	// Hand-computed mass and rotational inertia about the center of mass:
	// each circle has m = pi, Ic = m * 0.5 * r^2 about its own center plus
	// the parallel axis term m * d^2 with d = 1.
	m := Pi
	expectedInertia := 2.0 * (m*0.5 + m*1.0)
	tassert.InDelta(t, 2.0*m, w.BodyMass(id), 1e-12)
	tassert.InDelta(t, expectedInertia, b.inertia, 1e-11)
}

func TestMotionLocksZeroVelocities(t *testing.T) {
	def := DefaultWorldDef()

	w := NewWorld(&def)
	defer w.Destroy()

	bodyDef := DefaultBodyDef()
	bodyDef.Type = DynamicBody
	id := w.CreateBody(&bodyDef)

	w.SetBodyLinearVelocity(id, Vec2{X: 3.0, Y: 4.0})
	w.SetBodyAngularVelocity(id, 2.0)

	locks := MotionLocks{LinearX: true, LinearY: false, AngularZ: true}
	w.SetBodyMotionLocks(id, locks)
	tassert.Equal(t, locks, w.BodyMotionLocks(id))

	// Locked axes zero their velocity components.
	velocity := w.BodyLinearVelocity(id)
	tassert.InDelta(t, 0.0, velocity.X, 0.0)
	tassert.InDelta(t, 4.0, velocity.Y, 0.0)
	tassert.InDelta(t, 0.0, w.BodyAngularVelocity(id), 0.0)

	// Angular velocity writes are ignored while locked.
	w.SetBodyAngularVelocity(id, 5.0)
	tassert.InDelta(t, 0.0, w.BodyAngularVelocity(id), 0.0)
}

func TestBodyTransformRoundTrip(t *testing.T) {
	def := DefaultWorldDef()

	w := NewWorld(&def)
	defer w.Destroy()

	bodyDef := DefaultBodyDef()
	bodyDef.Type = DynamicBody
	bodyDef.Position = Vec2{X: 1.0, Y: 2.0}
	bodyDef.Rotation = MakeRot(0.5)
	id := w.CreateBody(&bodyDef)

	tassert.Equal(t, Vec2{X: 1.0, Y: 2.0}, w.BodyPosition(id))
	tassert.Equal(t, MakeRot(0.5), w.BodyRotation(id))

	position := Vec2{X: -3.0, Y: 7.0}
	rotation := MakeRot(-1.25)
	w.SetBodyTransform(id, position, rotation)

	tassert.Equal(t, position, w.BodyPosition(id))
	tassert.Equal(t, rotation, w.BodyRotation(id))

	// World/local point round trip.
	localPoint := Vec2{X: 0.5, Y: -0.25}
	worldPoint := TransformPoint(Transform{P: position, Q: rotation}, localPoint)
	back := w.BodyLocalPoint(id, worldPoint)
	tassert.InDelta(t, localPoint.X, back.X, 1e-14)
	tassert.InDelta(t, localPoint.Y, back.Y, 1e-14)
}

func TestBodyVelocitySetGet(t *testing.T) {
	def := DefaultWorldDef()

	w := NewWorld(&def)
	defer w.Destroy()

	bodyDef := DefaultBodyDef()
	bodyDef.Type = DynamicBody
	id := w.CreateBody(&bodyDef)

	w.SetBodyLinearVelocity(id, Vec2{X: 1.5, Y: -2.5})
	tassert.Equal(t, Vec2{X: 1.5, Y: -2.5}, w.BodyLinearVelocity(id))

	w.SetBodyAngularVelocity(id, 3.5)
	tassert.InDelta(t, 3.5, w.BodyAngularVelocity(id), 0.0)

	// Static bodies ignore velocity writes.
	staticDef := DefaultBodyDef()
	staticID := w.CreateBody(&staticDef)
	w.SetBodyLinearVelocity(staticID, Vec2{X: 1.0, Y: 1.0})
	tassert.Equal(t, Vec2Zero, w.BodyLinearVelocity(staticID))

	// Setting velocity on a sleeping body wakes it.
	w.SetBodyAwake(id, false)
	require.False(t, w.IsBodyAwake(id))
	w.SetBodyLinearVelocity(id, Vec2{X: 0.5, Y: 0.0})
	tassert.True(t, w.IsBodyAwake(id))
	tassert.Equal(t, Vec2{X: 0.5, Y: 0.0}, w.BodyLinearVelocity(id))
}

func TestBodyDampingGravityScaleSleepThreshold(t *testing.T) {
	def := DefaultWorldDef()

	w := NewWorld(&def)
	defer w.Destroy()

	bodyDef := DefaultBodyDef()
	bodyDef.Type = DynamicBody
	id := w.CreateBody(&bodyDef)

	w.SetBodyLinearDamping(id, 0.5)
	tassert.InDelta(t, 0.5, w.BodyLinearDamping(id), 0.0)

	w.SetBodyAngularDamping(id, 0.75)
	tassert.InDelta(t, 0.75, w.BodyAngularDamping(id), 0.0)

	w.SetBodyGravityScale(id, 2.0)
	tassert.InDelta(t, 2.0, w.BodyGravityScale(id), 0.0)

	tassert.True(t, w.IsBodySleepEnabled(id))
	w.EnableBodySleep(id, false)
	tassert.False(t, w.IsBodySleepEnabled(id))

	w.SetBodyBullet(id, true)
	tassert.True(t, w.IsBodyBullet(id))
	w.SetBodyBullet(id, false)
	tassert.False(t, w.IsBodyBullet(id))
}

func TestShapeProxyCounts(t *testing.T) {
	def := DefaultWorldDef()

	w := NewWorld(&def)
	defer w.Destroy()

	staticDef := DefaultBodyDef()
	staticID := w.CreateBody(&staticDef)

	dynamicDef := DefaultBodyDef()
	dynamicDef.Type = DynamicBody
	dynamicID := w.CreateBody(&dynamicDef)

	kinematicDef := DefaultBodyDef()
	kinematicDef.Type = KinematicBody
	kinematicID := w.CreateBody(&kinematicDef)

	shapeDef := DefaultShapeDef()
	circle := Circle{Center: Vec2Zero, Radius: 0.5}
	segment := Segment{Point1: Vec2{X: -1.0, Y: 0.0}, Point2: Vec2{X: 1.0, Y: 0.0}}

	sStatic := w.CreateSegmentShape(staticID, &shapeDef, &segment)
	sDynamic := w.CreateCircleShape(dynamicID, &shapeDef, &circle)
	w.CreateCircleShape(kinematicID, &shapeDef, &circle)

	tassert.Equal(t, 1, w.broadPhase.trees[StaticBody].proxyCount)
	tassert.Equal(t, 1, w.broadPhase.trees[DynamicBody].proxyCount)
	tassert.Equal(t, 1, w.broadPhase.trees[KinematicBody].proxyCount)

	w.DestroyShape(sDynamic, true)
	tassert.Equal(t, 0, w.broadPhase.trees[DynamicBody].proxyCount)

	w.DestroyShape(sStatic, true)
	tassert.Equal(t, 0, w.broadPhase.trees[StaticBody].proxyCount)

	tassert.Equal(t, 1, w.Counters().ShapeCount)
}

func TestShapeAABBMatchesComputed(t *testing.T) {
	def := DefaultWorldDef()

	w := NewWorld(&def)
	defer w.Destroy()

	bodyDef := DefaultBodyDef()
	bodyDef.Type = DynamicBody
	bodyDef.Position = Vec2{X: 2.0, Y: 3.0}
	bodyDef.Rotation = MakeRot(0.7)
	id := w.CreateBody(&bodyDef)

	shapeDef := DefaultShapeDef()
	circle := Circle{Center: Vec2{X: 0.5, Y: -0.5}, Radius: 0.5}
	sid := w.CreateCircleShape(id, &shapeDef, &circle)

	transform := Transform{P: w.BodyPosition(id), Q: w.BodyRotation(id)}
	expected := ComputeCircleAABB(&circle, transform)
	expected.LowerBound.X -= SpeculativeDistance
	expected.LowerBound.Y -= SpeculativeDistance
	expected.UpperBound.X += SpeculativeDistance
	expected.UpperBound.Y += SpeculativeDistance

	tassert.Equal(t, expected, w.getShape(sid).aabb)

	// SetBodyTransform refreshes the shape AABB the same way.
	w.SetBodyTransform(id, Vec2{X: -4.0, Y: 1.0}, MakeRot(-0.3))
	transform = Transform{P: w.BodyPosition(id), Q: w.BodyRotation(id)}
	expected = ComputeCircleAABB(&circle, transform)
	expected.LowerBound.X -= SpeculativeDistance
	expected.LowerBound.Y -= SpeculativeDistance
	expected.UpperBound.X += SpeculativeDistance
	expected.UpperBound.Y += SpeculativeDistance

	tassert.Equal(t, expected, w.getShape(sid).aabb)
}

func TestDestroyBodyDestroysShapes(t *testing.T) {
	def := DefaultWorldDef()

	w := NewWorld(&def)
	defer w.Destroy()

	bodyDef := DefaultBodyDef()
	bodyDef.Type = DynamicBody
	id := w.CreateBody(&bodyDef)

	shapeDef := DefaultShapeDef()
	circle := Circle{Center: Vec2Zero, Radius: 0.5}
	box := MakeBox(0.5, 0.5)
	capsule := Capsule{Center1: Vec2{X: -0.5, Y: 0.0}, Center2: Vec2{X: 0.5, Y: 0.0}, Radius: 0.25}

	s1 := w.CreateCircleShape(id, &shapeDef, &circle)
	s2 := w.CreatePolygonShape(id, &shapeDef, &box)
	s3 := w.CreateCapsuleShape(id, &shapeDef, &capsule)

	require.Equal(t, 3, w.BodyShapeCount(id))
	require.Equal(t, 3, w.Counters().ShapeCount)
	require.Equal(t, 3, w.broadPhase.trees[DynamicBody].proxyCount)

	w.DestroyBody(id)

	tassert.False(t, w.IsBodyValid(id))
	tassert.False(t, w.IsShapeValid(s1))
	tassert.False(t, w.IsShapeValid(s2))
	tassert.False(t, w.IsShapeValid(s3))
	tassert.Equal(t, 0, w.Counters().ShapeCount)
	tassert.Equal(t, 0, w.Counters().BodyCount)
	tassert.Equal(t, 0, w.Counters().IslandCount)
	tassert.Equal(t, 0, w.broadPhase.trees[DynamicBody].proxyCount)
}

func TestShapeAccessors(t *testing.T) {
	def := DefaultWorldDef()

	w := NewWorld(&def)
	defer w.Destroy()

	bodyDef := DefaultBodyDef()
	bodyDef.Type = DynamicBody
	id := w.CreateBody(&bodyDef)

	shapeDef := DefaultShapeDef()
	shapeDef.UserData = 99
	circle := Circle{Center: Vec2{X: 0.1, Y: 0.2}, Radius: 0.5}
	sid := w.CreateCircleShape(id, &shapeDef, &circle)

	tassert.False(t, w.IsShapeSensor(sid))
	tassert.InDelta(t, 1.0, w.ShapeDensity(sid), 0.0)
	tassert.InDelta(t, 0.6, w.ShapeFriction(sid), 1e-15)
	tassert.Equal(t, uint64(99), w.ShapeUserData(sid))

	w.SetShapeFriction(sid, 0.9)
	tassert.InDelta(t, 0.9, w.ShapeFriction(sid), 0.0)

	w.SetShapeRestitution(sid, 0.4)
	tassert.InDelta(t, 0.4, w.ShapeRestitution(sid), 0.0)

	// Density change recomputes mass.
	w.SetShapeDensity(sid, 2.0, true)
	tassert.InDelta(t, 2.0, w.ShapeDensity(sid), 0.0)
	tassert.InDelta(t, 2.0*Pi*0.25, w.BodyMass(id), 1e-12)

	// Point tests in world space.
	center := TransformPoint(Transform{P: w.BodyPosition(id), Q: w.BodyRotation(id)}, circle.Center)
	tassert.True(t, w.ShapeTestPoint(sid, center))
	tassert.False(t, w.ShapeTestPoint(sid, Add(center, Vec2{X: 10.0, Y: 0.0})))
}

func TestSetShapeFilterKeepsProxy(t *testing.T) {
	def := DefaultWorldDef()

	w := NewWorld(&def)
	defer w.Destroy()

	bodyDef := DefaultBodyDef()
	bodyDef.Type = DynamicBody
	id := w.CreateBody(&bodyDef)

	shapeDef := DefaultShapeDef()
	circle := Circle{Center: Vec2Zero, Radius: 0.5}
	sid := w.CreateCircleShape(id, &shapeDef, &circle)

	filter := w.ShapeFilter(sid)
	tassert.Equal(t, DefaultCategoryBits, filter.CategoryBits)

	// Changing only mask bits keeps the proxy (no category change).
	oldProxy := w.shapes[int(sid.index1)-1].proxyKey
	filter.MaskBits = 0x0F
	w.SetShapeFilter(sid, filter)
	tassert.Equal(t, filter, w.ShapeFilter(sid))
	tassert.Equal(t, oldProxy, w.shapes[int(sid.index1)-1].proxyKey)

	// Changing category bits destroys and recreates the proxy.
	filter.CategoryBits = 0x02
	w.SetShapeFilter(sid, filter)
	tassert.Equal(t, filter, w.ShapeFilter(sid))
	tassert.Equal(t, 1, w.broadPhase.trees[DynamicBody].proxyCount)
	tassert.Equal(t, filter.CategoryBits,
		w.broadPhase.trees[DynamicBody].nodes[proxyKeyID(w.shapes[int(sid.index1)-1].proxyKey)].CategoryBits)
}

func TestSensorShapeBookkeeping(t *testing.T) {
	def := DefaultWorldDef()

	w := NewWorld(&def)
	defer w.Destroy()

	bodyDef := DefaultBodyDef()
	bodyDef.Type = DynamicBody
	id := w.CreateBody(&bodyDef)

	shapeDef := DefaultShapeDef()
	shapeDef.IsSensor = true
	circle := Circle{Center: Vec2Zero, Radius: 0.5}
	sid1 := w.CreateCircleShape(id, &shapeDef, &circle)
	sid2 := w.CreateCircleShape(id, &shapeDef, &circle)

	require.True(t, w.IsShapeSensor(sid1))
	require.True(t, w.IsShapeSensor(sid2))
	require.Len(t, w.sensors, 2)
	tassert.Equal(t, 0, w.ShapeSensorCapacity(sid1))

	// Destroying the first sensor swaps the second into its slot and fixes
	// the back reference.
	w.DestroyShape(sid1, true)
	require.Len(t, w.sensors, 1)
	s2 := w.getShape(sid2)
	tassert.Equal(t, 0, s2.sensorIndex)
	tassert.Equal(t, s2.id, w.sensors[0].shapeID)
}

func newTestLoopChain(t *testing.T) (*World, ChainID) {
	t.Helper()

	def := DefaultWorldDef()
	w := NewWorld(&def)
	t.Cleanup(w.Destroy)

	bodyDef := DefaultBodyDef()
	id := w.CreateBody(&bodyDef)

	chainDef := DefaultChainDef()
	chainDef.Points = []Vec2{
		{X: -2.0, Y: 0.0},
		{X: -1.0, Y: 0.5},
		{X: 1.0, Y: 0.5},
		{X: 2.0, Y: 0.0},
		{X: 0.0, Y: -1.0},
	}
	chainDef.IsLoop = true

	chainID := w.CreateChain(id, &chainDef)
	require.True(t, w.IsChainValid(chainID))

	return w, chainID
}

func TestChainCreateDestroy(t *testing.T) {
	w, chainID := newTestLoopChain(t)

	// A loop of n points makes n segments.
	tassert.Equal(t, 5, w.ChainSegmentCount(chainID))
	tassert.Equal(t, 5, w.Counters().ShapeCount)

	segments := make([]ShapeID, 8)
	n := w.ChainSegments(chainID, segments)
	require.Equal(t, 5, n)

	for i := range n {
		require.True(t, w.IsShapeValid(segments[i]))
		s := w.getShape(segments[i])
		tassert.Equal(t, ChainSegmentShape, s.shapeType)
		tassert.Equal(t, int(chainID.index1)-1, s.chainSegment.ChainID)
	}

	// Chain materials fan out to all segments when there is one material.
	material := DefaultSurfaceMaterial()
	material.Friction = 0.9
	w.SetChainSurfaceMaterial(chainID, material, 0)

	for i := range n {
		tassert.InDelta(t, 0.9, w.ShapeFriction(segments[i]), 0.0)
	}

	w.DestroyChain(chainID)
	tassert.False(t, w.IsChainValid(chainID))
	tassert.Equal(t, 0, w.Counters().ShapeCount)

	for i := range n {
		tassert.False(t, w.IsShapeValid(segments[i]))
	}
}

// TestSetChainSurfaceMaterialOutOfRangePanics verifies that an out-of-range
// materialIndex panics without mutating any segment material, even with
// box2d_asserts disabled.
func TestSetChainSurfaceMaterialOutOfRangePanics(t *testing.T) {
	t.Parallel()

	w, chainID := newTestLoopChain(t)

	material := DefaultSurfaceMaterial()
	material.Friction = 0.9

	for _, idx := range []int{1, -1} {
		require.PanicsWithValue(t, "box2d: chain material index out of range", func() {
			w.SetChainSurfaceMaterial(chainID, material, idx)
		}, "materialIndex=%d on a 1-material chain must panic", idx)
	}

	segments := make([]ShapeID, w.ChainSegmentCount(chainID))
	n := w.ChainSegments(chainID, segments)
	require.Len(t, segments, n)

	wantFriction := DefaultSurfaceMaterial().Friction

	for _, segment := range segments {
		tassert.InDelta(t, wantFriction, w.ShapeFriction(segment), 1e-12,
			"rejected out-of-range SetChainSurfaceMaterial must not mutate segment materials")
	}
}

// TestSetChainSurfaceMaterialIndexesSolidSegments pins the setter's index
// space: materialIndex is a solid-segment index in ChainSegments order. An
// open chain of n points gets n materials but only n-3 solid segments
// (segment i takes Materials[i+1]; the end materials belong to ghosts), so the
// valid range is [0, ChainSegmentCount), or {0} for a single-material chain.
// It runs in both builds: before the fix the open per-point case tripped the
// box2d_asserts invariant on every call and hit a runtime index panic, rather
// than the range panic, in the default build.
func TestSetChainSurfaceMaterialIndexesSolidSegments(t *testing.T) {
	t.Parallel()

	const outOfRange = "box2d: chain material index out of range"

	points := []Vec2{{X: -3, Y: 0}, {X: -1, Y: 0}, {X: 1, Y: 1}, {X: 3, Y: 0}, {X: 4, Y: -1}}

	// seededFriction gives point material i a friction CreateChain cannot
	// confuse with the replacement value or the default material.
	seededFriction := func(i int) float64 { return float64(i+1) / 10 }

	tests := []struct {
		name   string
		isLoop bool
		single bool
		// wantSeed is the friction CreateChain gives solid segment i.
		wantSeed func(i int) float64
		segments int
	}{
		{
			name:     "open chain with per-point materials",
			wantSeed: func(i int) float64 { return seededFriction(i + 1) },
			segments: len(points) - 3,
		},
		{
			name:     "loop with per-point materials",
			isLoop:   true,
			wantSeed: seededFriction,
			segments: len(points),
		},
		{
			name:     "open chain with one material",
			single:   true,
			wantSeed: func(int) float64 { return seededFriction(0) },
			segments: len(points) - 3,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			newChain := func(t *testing.T) (*World, ChainID, []ShapeID) {
				t.Helper()

				worldDef := DefaultWorldDef()
				w := NewWorld(&worldDef)
				t.Cleanup(w.Destroy)

				bodyDef := DefaultBodyDef()
				body := w.CreateBody(&bodyDef)

				chainDef := DefaultChainDef()
				chainDef.Points = points
				chainDef.IsLoop = tc.isLoop

				materialCount := len(points)
				if tc.single {
					materialCount = 1
				}

				chainDef.Materials = make([]SurfaceMaterial, materialCount)
				for i := range chainDef.Materials {
					chainDef.Materials[i] = DefaultSurfaceMaterial()
					chainDef.Materials[i].Friction = seededFriction(i)
				}

				chainID := w.CreateChain(body, &chainDef)
				require.True(t, w.IsChainValid(chainID))

				segments := make([]ShapeID, w.ChainSegmentCount(chainID))
				require.Equal(t, tc.segments, w.ChainSegments(chainID, segments))

				for i, segment := range segments {
					require.InDelta(t, tc.wantSeed(i), w.ShapeFriction(segment), 1e-12,
						"CreateChain seed for segment %d", i)
				}

				return w, chainID, segments
			}

			replacement := DefaultSurfaceMaterial()
			replacement.Friction = 0.95

			validIndices := tc.segments
			if tc.single {
				validIndices = 1
			}

			for index := range validIndices {
				w, chainID, segments := newChain(t)

				require.NotPanics(t, func() {
					w.SetChainSurfaceMaterial(chainID, replacement, index)
				}, "materialIndex=%d is a valid solid-segment index", index)

				for i, segment := range segments {
					want := tc.wantSeed(i)
					if tc.single || i == index {
						want = replacement.Friction
					}

					tassert.InDelta(t, want, w.ShapeFriction(segment), 1e-12,
						"segment %d after SetChainSurfaceMaterial(%d)", i, index)
				}
			}

			w, chainID, segments := newChain(t)

			// len(points)-1 is the last ChainDef.Materials index; on an open
			// chain it is a ghost placeholder, not a solid segment.
			for _, index := range []int{-1, validIndices, len(points) - 1, len(points)} {
				if index < validIndices && index >= 0 {
					continue
				}

				require.PanicsWithValue(t, outOfRange, func() {
					w.SetChainSurfaceMaterial(chainID, replacement, index)
				}, "materialIndex=%d is outside [0, %d)", index, validIndices)
			}

			for i, segment := range segments {
				tassert.InDelta(t, tc.wantSeed(i), w.ShapeFriction(segment), 1e-12,
					"rejected SetChainSurfaceMaterial must not mutate segment %d", i)
			}
		})
	}
}

// TestDestroyShapeRejectsChainSegment pins the upstream b2DestroyShape guard
// (src/shape.c) that rejects destroying a chain segment which still has a
// parent chain shape. Without the guard the segment is freed out from under
// the chain and a later DestroyChain re-destroys the freed slot, double-
// decrementing the body's shape count and pushing NullIndex into the shape
// free list.
//
// In the release build the call is a silent no-op (mirrors upstream
// B2_ASSERT(false); return); in the box2d_asserts build the assert fires and
// the call panics before mutating any state.
func TestDestroyShapeRejectsChainSegment(t *testing.T) {
	t.Parallel()

	def := DefaultWorldDef()

	w := NewWorld(&def)
	defer w.Destroy()

	bodyDef := DefaultBodyDef()
	bodyID := w.CreateBody(&bodyDef)

	// Open chain of 6 points -> 3 segments (CreateChain, IsLoop == false).
	chainDef := DefaultChainDef()
	chainDef.Points = []Vec2{
		{X: -2.0, Y: 0.0},
		{X: -1.0, Y: 0.5},
		{X: 0.0, Y: 0.5},
		{X: 1.0, Y: 0.5},
		{X: 2.0, Y: 0.0},
		{X: 0.0, Y: -1.0},
	}

	chainID := w.CreateChain(bodyID, &chainDef)
	require.True(t, w.IsChainValid(chainID))

	const segCount = 3
	require.Equal(t, segCount, w.ChainSegmentCount(chainID))
	require.Equal(t, segCount, w.BodyShapeCount(bodyID))
	require.Equal(t, segCount, w.Counters().ShapeCount)

	segments := make([]ShapeID, segCount)
	require.Equal(t, segCount, w.ChainSegments(chainID, segments))

	for i := range segCount {
		require.True(t, w.IsShapeValid(segments[i]))
		s := w.getShape(segments[i])
		require.Equal(t, ChainSegmentShape, s.shapeType)
		require.Equal(t, int(chainID.index1)-1, s.chainSegment.ChainID)
	}

	// Snapshot the internal slot and the free list so the no-op can be
	// observed directly, not just through getters. The free list starts
	// empty: every shape so far is live.
	seg0 := w.getShape(segments[0])
	require.Equal(t, int(segments[0].index1)-1, seg0.id)
	require.Equal(t, int(chainID.index1)-1, seg0.chainSegment.ChainID)
	require.Empty(t, w.shapeIDPool.freeArray)

	// The illegal call: destroy a chain-owned segment via the public
	// DestroyShape API.
	if debugAsserts {
		// Upstream debug build: B2_ASSERT(false) fires before any mutation.
		tassert.PanicsWithValue(t, "box2d: assertion failed", func() {
			w.DestroyShape(segments[0], false)
		})
	} else {
		// Upstream release build: the guard returns early and the world is
		// untouched.
		tassert.NotPanics(t, func() { w.DestroyShape(segments[0], false) })

		// The segment is still live and still chain-owned.
		tassert.True(t, w.IsShapeValid(segments[0]))
		tassert.Equal(t, ChainSegmentShape, seg0.shapeType)
		tassert.Equal(t, int(chainID.index1)-1, seg0.chainSegment.ChainID)

		// The internal slot was not freed: the id is unchanged, the chain
		// back-pointer is intact, and the free list did not grow (the buggy
		// build frees the slot and pushes its id, leaving a dangling back-
		// pointer for the later DestroyChain double-destroy).
		tassert.Equal(t, int(segments[0].index1)-1, seg0.id, "segment slot id must not clear to NullIndex")
		tassert.Equal(t, int(chainID.index1)-1, seg0.chainSegment.ChainID, "chain back-pointer must survive")
		tassert.Empty(t, w.shapeIDPool.freeArray, "no id may be returned to the free list")

		// Counts are unchanged — the segment was not destroyed.
		tassert.Equal(t, segCount, w.BodyShapeCount(bodyID))
		tassert.Equal(t, segCount, w.Counters().ShapeCount)
	}

	// Either way the chain still destroys cleanly and frees exactly its own
	// segments; the chain body is drained to zero shapes.
	w.DestroyChain(chainID)
	tassert.False(t, w.IsChainValid(chainID))
	tassert.Equal(t, 0, w.BodyShapeCount(bodyID))
	tassert.Equal(t, 0, w.Counters().ShapeCount)

	for i := range segCount {
		tassert.False(t, w.IsShapeValid(segments[i]), "chain segment %d must be destroyed", i)
	}

	// The shape free list must hold only valid, in-range ids. The buggy
	// build pushed NullIndex during the double-destroy and the third
	// subsequent CreateCircleShape panicked with index out of range [-1].
	otherBody := w.CreateBody(&bodyDef)
	shapeDef := DefaultShapeDef()

	circle := Circle{Center: Vec2Zero, Radius: 0.5}
	for range segCount + 2 {
		sid := w.CreateCircleShape(otherBody, &shapeDef, &circle)
		tassert.True(t, w.IsShapeValid(sid))
	}

	for _, id := range w.shapeIDPool.freeArray {
		tassert.NotEqual(t, NullIndex, id, "free list must never contain NullIndex")
	}

	tassert.Equal(t, segCount+2, w.BodyShapeCount(otherBody))
}

// TestDestroyShapeGuardPreventsRecycledSlotCorruption pins the second half of
// the chain-segment corruption: in the buggy build, after a chain segment is
// illegally freed, the freed slot is recycled by an unrelated shape (allocs
// are LIFO) and a later DestroyChain follows the chain's stale shapeIndices
// into that slot and destroys the unrelated shape (silent data loss). With
// the guard the segment is never freed, so a new shape never recycles its
// slot and DestroyChain destroys only the chain's own segments.
func TestDestroyShapeGuardPreventsRecycledSlotCorruption(t *testing.T) {
	t.Parallel()

	def := DefaultWorldDef()

	w := NewWorld(&def)
	defer w.Destroy()

	groundDef := DefaultBodyDef()
	groundID := w.CreateBody(&groundDef)

	chainDef := DefaultChainDef()
	chainDef.Points = []Vec2{
		{X: -2.0, Y: 0.0},
		{X: -1.0, Y: 0.5},
		{X: 0.0, Y: 0.5},
		{X: 1.0, Y: 0.5},
		{X: 2.0, Y: 0.0},
		{X: 0.0, Y: -1.0},
	}
	chainID := w.CreateChain(groundID, &chainDef)
	require.True(t, w.IsChainValid(chainID))

	segments := make([]ShapeID, 3)
	require.Equal(t, 3, w.ChainSegments(chainID, segments))
	seg0Internal := int(segments[0].index1) - 1

	otherDef := DefaultBodyDef()
	otherDef.Type = DynamicBody
	otherDef.Position = Vec2{X: 0.0, Y: 5.0}
	otherBody := w.CreateBody(&otherDef)
	shapeDef := DefaultShapeDef()
	circle := Circle{Center: Vec2Zero, Radius: 0.5}

	// Attempt the illegal destroy. In the box2d_asserts build the guard
	// panics before any mutation; in the release build it is a silent no-op.
	if debugAsserts {
		tassert.PanicsWithValue(t, "box2d: assertion failed", func() {
			w.DestroyShape(segments[0], false)
		})
	} else {
		tassert.NotPanics(t, func() { w.DestroyShape(segments[0], false) })
	}

	// Create an unrelated circle AFTER the illegal destroy. In the buggy
	// release build the freed segment slot is the LIFO head of the free list,
	// so the circle reuses it and DestroyChain then destroys the circle.
	// With the guard the segment is never freed, so the circle gets a fresh
	// slot.
	otherShape := w.CreateCircleShape(otherBody, &shapeDef, &circle)
	require.True(t, w.IsShapeValid(otherShape))
	otherShapeInternal := int(otherShape.index1) - 1
	tassert.NotEqual(t, seg0Internal, otherShapeInternal,
		"the circle must not recycle the still-live chain segment's slot")

	// DestroyChain must destroy only the chain's segments and leave the
	// unrelated circle untouched.
	tassert.NotPanics(t, func() { w.DestroyChain(chainID) })
	tassert.False(t, w.IsChainValid(chainID))

	for i := range segments {
		tassert.False(t, w.IsShapeValid(segments[i]), "chain segment %d must be destroyed", i)
	}

	tassert.True(t, w.IsShapeValid(otherShape), "the unrelated circle must survive DestroyChain")
	tassert.Equal(t, CircleShape, w.getShape(otherShape).shapeType)
	tassert.Equal(t, otherBody, w.ShapeBody(otherShape))
	tassert.Equal(t, 1, w.BodyShapeCount(otherBody), "the circle's body keeps its one shape")
	tassert.Equal(t, 0, w.BodyShapeCount(groundID), "the chain body loses all its segments")
	tassert.Equal(t, 1, w.Counters().ShapeCount, "only the circle remains")

	for _, id := range w.shapeIDPool.freeArray {
		tassert.NotEqual(t, NullIndex, id, "free list must never contain NullIndex")
	}
}

func TestApplyForcesAndImpulses(t *testing.T) {
	def := DefaultWorldDef()

	w := NewWorld(&def)
	defer w.Destroy()

	bodyDef := DefaultBodyDef()
	bodyDef.Type = DynamicBody
	id := w.CreateBody(&bodyDef)

	shapeDef := DefaultShapeDef()
	circle := Circle{Center: Vec2Zero, Radius: 1.0}
	w.CreateCircleShape(id, &shapeDef, &circle)

	// Impulse to center: dv = J / m.
	mass := w.BodyMass(id)
	w.ApplyBodyLinearImpulseToCenter(id, Vec2{X: mass, Y: 0.0}, true)
	velocity := w.BodyLinearVelocity(id)
	tassert.InDelta(t, 1.0, velocity.X, 1e-12)
	tassert.InDelta(t, 0.0, velocity.Y, 1e-12)

	// Angular impulse: dw = L / I.
	b := w.getBodyFullID(id)
	w.ApplyBodyAngularImpulse(id, b.inertia, true)
	tassert.InDelta(t, 1.0, w.BodyAngularVelocity(id), 1e-12)

	// Force to center accumulates on the body sim until the solver runs.
	w.ApplyBodyForceToCenter(id, Vec2{X: 10.0, Y: 0.0}, true)
	bSim := w.getBodySim(b)
	tassert.Equal(t, Vec2{X: 10.0, Y: 0.0}, bSim.force)
}
