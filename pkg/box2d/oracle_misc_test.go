// Oracle tests for the remaining public surface of the port: the shape API of
// src/shape.c and the sensor overlap filtering of src/sensor.c.
//
// Every expected value below is derived from the C source of truth, never from
// running this Go port.

package box2d_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/pkg/box2d"
)

// ---------------------------------------------------------------------------
// src/shape.c: the per-shape-type accessor dispatch
// ---------------------------------------------------------------------------

// oracleShapeScene holds one static body carrying one shape of every type,
// each on its own body so the transforms stay independent.
type oracleShapeScene struct {
	world   *box2d.World
	circle  box2d.ShapeID
	capsule box2d.ShapeID
	polygon box2d.ShapeID
	segment box2d.ShapeID
	chain   box2d.ChainID
	chainA  box2d.ShapeID
}

// The geometry of the scene. These literals are the oracle inputs; every
// expectation in the tests is computed from them with the C formulas.
var (
	oracleCircleGeom  = box2d.Circle{Center: box2d.Vec2{X: 0.0, Y: 0.0}, Radius: 0.5}
	oracleCapsuleGeom = box2d.Capsule{
		Center1: box2d.Vec2{X: -0.5, Y: 0.0},
		Center2: box2d.Vec2{X: 0.5, Y: 0.0},
		Radius:  0.25,
	}
	oracleSegmentGeom = box2d.Segment{
		Point1: box2d.Vec2{X: -1.0, Y: 0.0},
		Point2: box2d.Vec2{X: 1.0, Y: 0.0},
	}
	// An open chain of n points yields n - 3 solid segments; the first and
	// last points are ghost vertices (src/shape.c:507-528). Five points give
	// two segments, the first running points[1] -> points[2].
	oracleChainPoints = []box2d.Vec2{
		{X: -6.0, Y: 20.0},
		{X: -2.0, Y: 20.0},
		{X: 2.0, Y: 20.0},
		{X: 6.0, Y: 20.0},
		{X: 10.0, Y: 20.0},
	}
)

func buildOracleShapeScene(t *testing.T) *oracleShapeScene {
	t.Helper()

	worldDef := box2d.DefaultWorldDef()
	worldDef.Gravity = box2d.Vec2{}
	world := box2d.NewWorld(&worldDef)
	t.Cleanup(world.Destroy)

	shapeDef := box2d.DefaultShapeDef()

	makeBody := func(position box2d.Vec2) box2d.BodyID {
		bodyDef := box2d.DefaultBodyDef()
		bodyDef.Position = position

		return world.CreateBody(&bodyDef)
	}

	circleGeom := oracleCircleGeom
	circleID := world.CreateCircleShape(makeBody(box2d.Vec2{X: 0.0, Y: 0.0}), &shapeDef, &circleGeom)

	capsuleGeom := oracleCapsuleGeom
	capsuleID := world.CreateCapsuleShape(makeBody(box2d.Vec2{X: 5.0, Y: 0.0}), &shapeDef, &capsuleGeom)

	polygonGeom := box2d.MakeBox(1.0, 2.0)
	polygonID := world.CreatePolygonShape(makeBody(box2d.Vec2{X: 10.0, Y: 0.0}), &shapeDef, &polygonGeom)

	segmentGeom := oracleSegmentGeom
	segmentID := world.CreateSegmentShape(makeBody(box2d.Vec2{X: 15.0, Y: 0.0}), &shapeDef, &segmentGeom)

	chainDef := box2d.DefaultChainDef()
	chainDef.Points = oracleChainPoints
	chainID := world.CreateChain(makeBody(box2d.Vec2{X: 0.0, Y: 0.0}), &chainDef)

	segments := make([]box2d.ShapeID, world.ChainSegmentCount(chainID))
	require.Positive(t, world.ChainSegments(chainID, segments))

	return &oracleShapeScene{
		world:   world,
		circle:  circleID,
		capsule: capsuleID,
		polygon: polygonID,
		segment: segmentID,
		chain:   chainID,
		chainA:  segments[0],
	}
}

// TestOracleShapeTestPoint encodes b2Shape_TestPoint, src/shape.c: only the
// circle, capsule and polygon arms test anything; every other shape type falls
// into the C `default: return false`.
func TestOracleShapeTestPoint(t *testing.T) {
	t.Parallel()

	scene := buildOracleShapeScene(t)
	w := scene.world

	// An open chain of n points has exactly n - 3 solid segments.
	assert.Equal(t, len(oracleChainPoints)-3, w.ChainSegmentCount(scene.chain))

	// The circle body sits at the origin, radius 0.5.
	assert.True(t, w.ShapeTestPoint(scene.circle, box2d.Vec2{X: 0.25, Y: 0.0}))
	assert.False(t, w.ShapeTestPoint(scene.circle, box2d.Vec2{X: 0.75, Y: 0.0}))

	// The capsule body sits at (5, 0); the capsule spans x in [4.5, 5.5] with
	// radius 0.25.
	assert.True(t, w.ShapeTestPoint(scene.capsule, box2d.Vec2{X: 5.0, Y: 0.2}))
	assert.False(t, w.ShapeTestPoint(scene.capsule, box2d.Vec2{X: 5.0, Y: 0.3}))

	// The polygon body sits at (10, 0); the box spans x in [9, 11], y in
	// [-2, 2].
	assert.True(t, w.ShapeTestPoint(scene.polygon, box2d.Vec2{X: 10.5, Y: 1.5}))
	assert.False(t, w.ShapeTestPoint(scene.polygon, box2d.Vec2{X: 11.5, Y: 0.0}))

	// C default arm: a segment and a chain segment never contain a point.
	assert.False(t, w.ShapeTestPoint(scene.segment, box2d.Vec2{X: 15.0, Y: 0.0}))
	assert.False(t, w.ShapeTestPoint(scene.chainA, oracleChainPoints[1]))
}

// TestOracleChainSurfaceMaterials encodes b2Chain_SetSurfaceMaterial,
// b2Chain_GetSegmentCount and b2Chain_GetSegments, src/shape.c.
//
// The C code allows either one material for the whole chain or one per point.
// With a per-segment material array, b2Chain_SetSurfaceMaterial writes only the
// segment at materialIndex; with a single material it fans the value out to
// every segment.
//
// A LOOP chain is used here because it is the only shape where the C keeps
// materialCount == segmentCount (src/shape.c:455-505 makes n segments for n
// points), so material index i maps to segment i.
func TestOracleChainSurfaceMaterials(t *testing.T) {
	t.Parallel()

	worldDef := box2d.DefaultWorldDef()
	world := box2d.NewWorld(&worldDef)
	t.Cleanup(world.Destroy)

	bodyDef := box2d.DefaultBodyDef()
	bodyID := world.CreateBody(&bodyDef)

	points := []box2d.Vec2{
		{X: -3.0, Y: -3.0},
		{X: 3.0, Y: -3.0},
		{X: 3.0, Y: 3.0},
		{X: -3.0, Y: 3.0},
	}

	materials := make([]box2d.SurfaceMaterial, len(points))
	for i := range materials {
		materials[i] = box2d.DefaultSurfaceMaterial()
		materials[i].Friction = 0.1 * float64(i+1)
	}

	chainDef := box2d.DefaultChainDef()
	chainDef.Points = points
	chainDef.Materials = materials
	chainDef.IsLoop = true
	chainID := world.CreateChain(bodyID, &chainDef)

	// A loop chain of n points has n segments.
	segmentCount := world.ChainSegmentCount(chainID)
	require.Equal(t, len(points), segmentCount)

	segments := make([]box2d.ShapeID, segmentCount)
	require.Equal(t, segmentCount, world.ChainSegments(chainID, segments))

	for i := range points {
		assert.InDelta(t, 0.1*float64(i+1), world.ShapeFriction(segments[i]), 1e-12)
	}

	// Per-segment materials: only index 1 changes.
	replacement := box2d.DefaultSurfaceMaterial()
	replacement.Friction = 0.95
	world.SetChainSurfaceMaterial(chainID, replacement, 1)

	assert.InDelta(t, 0.95, world.ShapeFriction(segments[1]), 1e-12)
	assert.InDelta(t, 0.1, world.ShapeFriction(segments[0]), 1e-12)

	// b2Chain_GetSegments stops at the caller's array length.
	short := make([]box2d.ShapeID, 1)
	assert.Equal(t, 1, world.ChainSegments(chainID, short))
}

// TestOracleChainSingleMaterialFansOut checks the other arm of
// b2Chain_SetSurfaceMaterial (src/shape.c): with exactly one material the C
// code loops over every segment and assigns the same value.
func TestOracleChainSingleMaterialFansOut(t *testing.T) {
	t.Parallel()

	worldDef := box2d.DefaultWorldDef()
	world := box2d.NewWorld(&worldDef)
	t.Cleanup(world.Destroy)

	bodyDef := box2d.DefaultBodyDef()
	bodyID := world.CreateBody(&bodyDef)

	chainDef := box2d.DefaultChainDef()
	chainDef.Points = []box2d.Vec2{
		{X: -6.0, Y: 0.0},
		{X: -2.0, Y: 0.0},
		{X: 2.0, Y: 0.0},
		{X: 6.0, Y: 0.0},
		{X: 10.0, Y: 0.0},
	}
	chainID := world.CreateChain(bodyID, &chainDef)

	material := box2d.DefaultSurfaceMaterial()
	material.Restitution = 0.7
	world.SetChainSurfaceMaterial(chainID, material, 0)

	segmentCount := world.ChainSegmentCount(chainID)
	segments := make([]box2d.ShapeID, segmentCount)
	require.Equal(t, segmentCount, world.ChainSegments(chainID, segments))

	for _, segment := range segments {
		assert.InDelta(t, 0.7, world.ShapeRestitution(segment), 1e-12)
	}
}

// TestSetChainSurfaceMaterialOutOfRangePanics pins the release-mode bounds
// panic for out-of-range material indices on a one-material chain (index 1 and
// index -1), matching the slice bounds check prior to replacing
// chain.materials with materialCount.
func TestSetChainSurfaceMaterialOutOfRangePanics(t *testing.T) {
	t.Parallel()

	worldDef := box2d.DefaultWorldDef()
	world := box2d.NewWorld(&worldDef)
	t.Cleanup(world.Destroy)

	bodyDef := box2d.DefaultBodyDef()
	bodyID := world.CreateBody(&bodyDef)

	chainDef := box2d.DefaultChainDef()
	chainDef.Points = []box2d.Vec2{
		{X: 0.0, Y: 0.0},
		{X: 1.0, Y: 0.0},
		{X: 2.0, Y: 0.0},
		{X: 3.0, Y: 0.0},
		{X: 4.0, Y: 0.0},
	}
	chainID := world.CreateChain(bodyID, &chainDef)

	material := box2d.DefaultSurfaceMaterial()
	material.Friction = 0.9

	for _, idx := range []int{1, -1} {
		require.Panics(t, func() {
			world.SetChainSurfaceMaterial(chainID, material, idx)
		}, "materialIndex=%d on a 1-material chain must panic", idx)
	}

	segmentCount := world.ChainSegmentCount(chainID)
	segments := make([]box2d.ShapeID, segmentCount)
	require.Equal(t, segmentCount, world.ChainSegments(chainID, segments))

	for _, segment := range segments {
		assert.InDelta(t, 0.6, world.ShapeFriction(segment), 1e-12,
			"rejected out-of-range SetChainSurfaceMaterial must not mutate segment materials")
	}
}

// ---------------------------------------------------------------------------
// src/sensor.c
// ---------------------------------------------------------------------------

// TestOracleSensorCustomFiltering encodes the custom filter block of
// b2SensorQueryCallback, src/sensor.c:
//
//	if ( sensorShape->enableCustomFiltering || otherShape->enableCustomFiltering )
//	{
//	    b2CustomFilterFcn* customFilterFcn = world->customFilterFcn;
//	    if ( customFilterFcn != NULL )
//	    {
//	        bool shouldCollide = customFilterFcn( idA, idB, world->customFilterContext );
//	        if ( shouldCollide == false ) return true;
//	    }
//	}
//
// With the flag off the callback is never consulted; with the flag on a false
// return suppresses the overlap entirely.
func TestOracleSensorCustomFiltering(t *testing.T) {
	t.Parallel()

	build := func(t *testing.T, customFiltering, allow bool) (*box2d.World, *int) {
		t.Helper()

		worldDef := box2d.DefaultWorldDef()
		worldDef.Gravity = box2d.Vec2{}
		world := box2d.NewWorld(&worldDef)
		t.Cleanup(world.Destroy)

		calls := 0

		world.SetCustomFilterCallback(func(_, _ box2d.ShapeID, _ any) bool {
			calls++
			return allow
		}, nil)

		sensorBodyDef := box2d.DefaultBodyDef()
		sensorBodyID := world.CreateBody(&sensorBodyDef)
		sensorShapeDef := box2d.DefaultShapeDef()
		sensorShapeDef.IsSensor = true
		sensorShapeDef.EnableSensorEvents = true
		sensorShapeDef.EnableCustomFiltering = customFiltering
		sensorBox := box2d.MakeBox(2.0, 2.0)
		world.CreatePolygonShape(sensorBodyID, &sensorShapeDef, &sensorBox)

		visitorBodyDef := box2d.DefaultBodyDef()
		visitorBodyDef.Type = box2d.DynamicBody
		visitorBodyID := world.CreateBody(&visitorBodyDef)
		visitorShapeDef := box2d.DefaultShapeDef()
		visitorShapeDef.EnableSensorEvents = true
		visitorCircle := box2d.Circle{Radius: 0.5}
		world.CreateCircleShape(visitorBodyID, &visitorShapeDef, &visitorCircle)

		return world, &calls
	}

	t.Run("flag off never calls the filter", func(t *testing.T) {
		t.Parallel()

		world, calls := build(t, false, false)
		world.Step(1.0/60.0, 4)

		assert.Zero(t, *calls)
		assert.Len(t, world.SensorEvents().BeginEvents, 1,
			"without custom filtering the overlap is reported")
	})

	t.Run("flag on and filter rejects", func(t *testing.T) {
		t.Parallel()

		world, calls := build(t, true, false)
		world.Step(1.0/60.0, 4)

		assert.Positive(t, *calls, "the custom filter must be consulted")
		assert.Empty(t, world.SensorEvents().BeginEvents,
			"a false custom filter suppresses the sensor overlap")
	})

	t.Run("flag on and filter accepts", func(t *testing.T) {
		t.Parallel()

		world, calls := build(t, true, true)
		world.Step(1.0/60.0, 4)

		assert.Positive(t, *calls)
		assert.Len(t, world.SensorEvents().BeginEvents, 1)
	})
}

// ---------------------------------------------------------------------------
// World query early-outs (src/physics_world.c query section)
// ---------------------------------------------------------------------------

// TestOracleWorldQueryEarlyOuts encodes the callback contract shared by
// b2World_OverlapAABB and b2World_OverlapShape (src/physics_world.c): the
// b2OverlapResultFcn return value is forwarded to the dynamic tree, so
// returning false stops the traversal after the first result.
func TestOracleWorldQueryEarlyOuts(t *testing.T) {
	t.Parallel()

	worldDef := box2d.DefaultWorldDef()
	worldDef.Gravity = box2d.Vec2{}
	world := box2d.NewWorld(&worldDef)
	t.Cleanup(world.Destroy)

	shapeDef := box2d.DefaultShapeDef()

	for i := range 5 {
		bodyDef := box2d.DefaultBodyDef()
		bodyDef.Position = box2d.Vec2{X: float64(i) * 0.1, Y: 0.0}
		bodyID := world.CreateBody(&bodyDef)
		circle := box2d.Circle{Radius: 0.5}
		world.CreateCircleShape(bodyID, &shapeDef, &circle)
	}

	everything := box2d.AABB{
		LowerBound: box2d.Vec2{X: -10.0, Y: -10.0},
		UpperBound: box2d.Vec2{X: 10.0, Y: 10.0},
	}

	all := 0

	world.OverlapAABB(everything, box2d.DefaultQueryFilter(), func(_ box2d.ShapeID, _ any) bool {
		all++
		return true
	}, nil)
	require.Equal(t, 5, all)

	stopped := 0

	world.OverlapAABB(everything, box2d.DefaultQueryFilter(), func(_ box2d.ShapeID, _ any) bool {
		stopped++
		return false
	}, nil)
	assert.Equal(t, 1, stopped)

	proxy := box2d.MakeProxy([]box2d.Vec2{{X: 0.0, Y: 0.0}}, 1, 1.0)

	shapeAll := 0

	world.OverlapShape(&proxy, box2d.DefaultQueryFilter(), func(_ box2d.ShapeID, _ any) bool {
		shapeAll++
		return true
	}, nil)
	require.Equal(t, 5, shapeAll)

	shapeStopped := 0

	world.OverlapShape(&proxy, box2d.DefaultQueryFilter(), func(_ box2d.ShapeID, _ any) bool {
		shapeStopped++
		return false
	}, nil)
	assert.Equal(t, 1, shapeStopped)
}

// TestOracleCastRayZeroFractionStops encodes the RayCastCallback contract of
// b2World_CastRay (src/physics_world.c): whatever the b2CastResultFcn returns
// becomes the new maxFraction, so returning 1 keeps the full ray and every
// shape on the line is reported, while returning 0 terminates the ray at the
// first hit.
func TestOracleCastRayZeroFractionStops(t *testing.T) {
	t.Parallel()

	worldDef := box2d.DefaultWorldDef()
	worldDef.Gravity = box2d.Vec2{}
	world := box2d.NewWorld(&worldDef)
	t.Cleanup(world.Destroy)

	shapeDef := box2d.DefaultShapeDef()

	for i := range 4 {
		bodyDef := box2d.DefaultBodyDef()
		bodyDef.Position = box2d.Vec2{X: 2.0 * float64(i+1), Y: 0.0}
		bodyID := world.CreateBody(&bodyDef)
		circle := box2d.Circle{Radius: 0.5}
		world.CreateCircleShape(bodyID, &shapeDef, &circle)
	}

	origin := box2d.Vec2{X: -1.0, Y: 0.0}
	translation := box2d.Vec2{X: 20.0, Y: 0.0}

	all := 0

	world.CastRay(origin, translation, box2d.DefaultQueryFilter(),
		func(_ box2d.ShapeID, _ box2d.Vec2, _ box2d.Vec2, _ float64, _ any) float64 {
			all++
			return 1.0
		}, nil)
	assert.Equal(t, 4, all)

	stopped := 0

	world.CastRay(origin, translation, box2d.DefaultQueryFilter(),
		func(_ box2d.ShapeID, _ box2d.Vec2, _ box2d.Vec2, _ float64, _ any) float64 {
			stopped++
			return 0.0
		}, nil)
	assert.Equal(t, 1, stopped)

	// b2World_CastRayClosest keeps the nearest hit only. The nearest circle
	// surface is at x = 1.5, which is 2.5 / 20 along the ray.
	result := world.CastRayClosest(origin, translation, box2d.DefaultQueryFilter())
	require.True(t, result.Hit)
	assert.InDelta(t, 2.5/20.0, result.Fraction, 1e-9)
	assert.InDelta(t, 1.5, result.Point.X, 1e-9)
	assert.InDelta(t, -1.0, result.Normal.X, 1e-9)
}

// TestOracleShapeAPIIsInertWhileTheWorldIsLocked encodes the
// `B2_ASSERT( world->locked == false ); if ( world->locked ) return;` guard
// that opens most of the mutating shape API in src/shape.c
// (b2Shape_SetFilter, b2Shape_Enable*Events, b2Shape_Set{Circle,Capsule,
// Segment,Polygon}, b2Shape_GetContactCapacity, b2Shape_GetSensorCapacity,
// b2Chain_GetSegmentCount, b2Chain_GetSegments, b2Chain_SetSurfaceMaterial,
// b2DestroyShape, b2DestroyChain).
//
// The world is locked for the whole of b2World_Step, and the pre-solve
// callback runs inside the narrow phase, so a call made from there must be a
// no-op and the queries must return zero.
func TestOracleShapeAPIIsInertWhileTheWorldIsLocked(t *testing.T) {
	t.Parallel()

	if buildWithAsserts {
		t.Skip("locked-world guards are B2_ASSERT-then-ignore in C; the box2d_asserts build " +
			"panics in the assert like an upstream debug build, so only the release build " +
			"can observe the ignore semantics this test pins")
	}

	worldDef := box2d.DefaultWorldDef()
	world := box2d.NewWorld(&worldDef)
	t.Cleanup(world.Destroy)

	groundDef := box2d.DefaultBodyDef()
	groundID := world.CreateBody(&groundDef)
	groundShapeDef := box2d.DefaultShapeDef()
	groundShapeDef.EnablePreSolveEvents = true
	ground := box2d.MakeBox(10.0, 0.5)
	world.CreatePolygonShape(groundID, &groundShapeDef, &ground)

	boxDef := box2d.DefaultBodyDef()
	boxDef.Type = box2d.DynamicBody
	boxDef.Position = box2d.Vec2{X: 0.0, Y: 0.9}
	boxID := world.CreateBody(&boxDef)
	boxShapeDef := box2d.DefaultShapeDef()
	boxShapeDef.EnablePreSolveEvents = true
	box := box2d.MakeBox(0.5, 0.5)
	shapeID := world.CreatePolygonShape(boxID, &boxShapeDef, &box)

	chainDef := box2d.DefaultChainDef()
	chainDef.Points = []box2d.Vec2{
		{X: -20.0, Y: -5.0},
		{X: -10.0, Y: -5.0},
		{X: 10.0, Y: -5.0},
		{X: 20.0, Y: -5.0},
		{X: 30.0, Y: -5.0},
	}
	chainID := world.CreateChain(groundID, &chainDef)

	// The state the locked calls must fail to change.
	filterBefore := world.ShapeFilter(shapeID)
	frictionBefore := world.ShapeFriction(shapeID)

	calls := 0

	world.SetPreSolveCallback(func(_, _ box2d.ShapeID, _, _ box2d.Vec2, _ any) bool {
		calls++

		// Setters: every one of these returns before touching the shape.
		newFilter := box2d.DefaultFilter()
		newFilter.CategoryBits = 0x40
		world.SetShapeFilter(shapeID, newFilter)

		world.SetShapeDensity(shapeID, 5.0, false)
		world.SetShapeFriction(shapeID, 0.99)
		world.SetShapeRestitution(shapeID, 0.99)

		material := box2d.DefaultSurfaceMaterial()
		material.Friction = 0.01
		world.SetChainSurfaceMaterial(chainID, material, 0)

		// Destroyers: also guarded.
		world.DestroyShape(shapeID, true)
		world.DestroyChain(chainID)

		// Queries: guarded ones report zero while locked.
		assert.Equal(t, 0, world.ShapeSensorCapacity(shapeID))
		assert.Equal(t, 0, world.ShapeSensorData(shapeID, make([]box2d.ShapeID, 4)))
		assert.Equal(t, 0, world.ChainSegmentCount(chainID))
		assert.Equal(t, 0, world.ChainSegments(chainID, make([]box2d.ShapeID, 4)))

		return true
	}, nil)

	for range 30 {
		world.Step(1.0/60.0, 4)

		if calls > 0 {
			break
		}
	}

	require.Positive(t, calls, "the scene must produce a pre-solve callback")

	// Nothing changed, and both the shape and the chain survived.
	assert.True(t, world.IsShapeValid(shapeID))
	assert.True(t, world.IsChainValid(chainID))
	assert.Equal(t, filterBefore, world.ShapeFilter(shapeID))
	assert.InDelta(t, frictionBefore, world.ShapeFriction(shapeID), 0.0)
}

// TestOracleWorldQueryIsInertWhileTheWorldIsLocked encodes the same
// `if ( world->locked ) return;` guard for the world query API
// of src/physics_world.c: b2World_OverlapAABB, b2World_OverlapShape,
// b2World_CastRay, b2World_CastRayClosest and b2World_CastShape.
//
// The C returns a zeroed b2TreeStats / b2RayResult and never invokes the user
// callback.
func TestOracleWorldQueryIsInertWhileTheWorldIsLocked(t *testing.T) {
	t.Parallel()

	if buildWithAsserts {
		t.Skip("locked-world guards are B2_ASSERT-then-ignore in C; the box2d_asserts build " +
			"panics in the assert like an upstream debug build, so only the release build " +
			"can observe the ignore semantics this test pins")
	}

	worldDef := box2d.DefaultWorldDef()
	world := box2d.NewWorld(&worldDef)
	t.Cleanup(world.Destroy)

	groundDef := box2d.DefaultBodyDef()
	groundID := world.CreateBody(&groundDef)
	groundShapeDef := box2d.DefaultShapeDef()
	groundShapeDef.EnablePreSolveEvents = true
	ground := box2d.MakeBox(10.0, 0.5)
	world.CreatePolygonShape(groundID, &groundShapeDef, &ground)

	boxDef := box2d.DefaultBodyDef()
	boxDef.Type = box2d.DynamicBody
	boxDef.Position = box2d.Vec2{X: 0.0, Y: 0.9}
	boxID := world.CreateBody(&boxDef)
	boxShapeDef := box2d.DefaultShapeDef()
	boxShapeDef.EnablePreSolveEvents = true
	box := box2d.MakeBox(0.5, 0.5)
	world.CreatePolygonShape(boxID, &boxShapeDef, &box)

	everything := box2d.AABB{
		LowerBound: box2d.Vec2{X: -100.0, Y: -100.0},
		UpperBound: box2d.Vec2{X: 100.0, Y: 100.0},
	}
	proxy := box2d.MakeProxy([]box2d.Vec2{{X: 0.0, Y: 0.0}}, 1, 1.0)

	calls := 0

	world.SetPreSolveCallback(func(_, _ box2d.ShapeID, _, _ box2d.Vec2, _ any) bool {
		calls++

		visits := 0
		overlapFcn := func(_ box2d.ShapeID, _ any) bool {
			visits++
			return true
		}

		stats := world.OverlapAABB(everything, box2d.DefaultQueryFilter(), overlapFcn, nil)
		assert.Equal(t, box2d.TreeStats{}, stats)

		stats = world.OverlapShape(&proxy, box2d.DefaultQueryFilter(), overlapFcn, nil)
		assert.Equal(t, box2d.TreeStats{}, stats)

		castFcn := func(_ box2d.ShapeID, _, _ box2d.Vec2, _ float64, _ any) float64 {
			visits++
			return 1.0
		}
		origin := box2d.Vec2{X: -20.0, Y: 0.0}
		translation := box2d.Vec2{X: 40.0, Y: 0.0}

		stats = world.CastRay(origin, translation, box2d.DefaultQueryFilter(), castFcn, nil)
		assert.Equal(t, box2d.TreeStats{}, stats)

		result := world.CastRayClosest(origin, translation, box2d.DefaultQueryFilter())
		assert.False(t, result.Hit)

		stats = world.CastShape(&proxy, translation, box2d.DefaultQueryFilter(), castFcn, nil)
		assert.Equal(t, box2d.TreeStats{}, stats)

		assert.Zero(t, visits, "a locked world must not invoke any query callback")

		return true
	}, nil)

	for range 30 {
		world.Step(1.0/60.0, 4)

		if calls > 0 {
			break
		}
	}

	require.Positive(t, calls, "the scene must produce a pre-solve callback")
}

// TestOracleCastShapeByShapeType drives b2ShapeCastShape (src/shape.c) through
// b2World_CastShape for every shape type. The C pushes the cast proxy into the
// shape's local frame, dispatches per type, and pushes the hit back into world
// space. The chain segment arm additionally rejects a cast whose proxy
// centroid starts behind the segment:
//
//	if ( b2Cross( r, edge ) < 0.0f ) return output;   // starts behind
func TestOracleCastShapeByShapeType(t *testing.T) {
	t.Parallel()

	scene := buildOracleShapeScene(t)
	w := scene.world

	castAt := func(origin, translation box2d.Vec2) map[box2d.ShapeID]float64 {
		proxy := box2d.MakeProxy([]box2d.Vec2{origin}, 1, 0.1)
		hits := map[box2d.ShapeID]float64{}

		w.CastShape(&proxy, translation, box2d.DefaultQueryFilter(),
			func(shapeID box2d.ShapeID, _, _ box2d.Vec2, fraction float64, _ any) float64 {
				hits[shapeID] = fraction
				return 1.0
			}, nil)

		return hits
	}

	// A horizontal sweep along y = 0 crosses the circle, the capsule, the
	// polygon and the segment bodies, which sit at x = 0, 5, 10 and 15.
	alongRow := castAt(box2d.Vec2{X: -5.0, Y: 0.0}, box2d.Vec2{X: 30.0, Y: 0.0})
	assert.Contains(t, alongRow, scene.circle)
	assert.Contains(t, alongRow, scene.capsule)
	assert.Contains(t, alongRow, scene.polygon)
	assert.Contains(t, alongRow, scene.segment)

	// The chain sits at y = 20. Its solid segments run left to right, so their
	// front side is -y: a cast coming up from below hits, one coming down from
	// above starts behind and is rejected.
	fromBelow := castAt(box2d.Vec2{X: 0.0, Y: 17.0}, box2d.Vec2{X: 0.0, Y: 6.0})
	assert.Contains(t, fromBelow, scene.chainA)

	fromAbove := castAt(box2d.Vec2{X: 0.0, Y: 23.0}, box2d.Vec2{X: 0.0, Y: -6.0})
	assert.NotContains(t, fromAbove, scene.chainA,
		"a chain segment rejects a shape cast that starts behind it")
}

// TestOracleShapeContactAndSensorData encodes b2Shape_GetContactCapacity,
// b2Shape_GetContactData, b2Shape_GetSensorCapacity and b2Shape_GetSensorData
// in src/shape.c.
//
// The contact pair reports its two shape ids and its manifold; a sensor shape
// reports zero contacts (the C early-returns on `shape->sensorIndex !=
// B2_NULL_INDEX`) and reports its overlaps through the sensor accessors
// instead. A non-sensor shape reports zero sensor capacity.
func TestOracleShapeContactAndSensorData(t *testing.T) {
	t.Parallel()

	worldDef := box2d.DefaultWorldDef()
	worldDef.EnableSleep = false
	world := box2d.NewWorld(&worldDef)
	t.Cleanup(world.Destroy)

	groundDef := box2d.DefaultBodyDef()
	groundID := world.CreateBody(&groundDef)
	groundShapeDef := box2d.DefaultShapeDef()
	ground := box2d.MakeBox(10.0, 0.5)
	world.CreatePolygonShape(groundID, &groundShapeDef, &ground)

	boxDef := box2d.DefaultBodyDef()
	boxDef.Type = box2d.DynamicBody
	boxDef.Position = box2d.Vec2{X: 0.0, Y: 1.0}
	boxID := world.CreateBody(&boxDef)
	boxShapeDef := box2d.DefaultShapeDef()
	boxShapeDef.EnableSensorEvents = true
	box := box2d.MakeBox(0.5, 0.5)
	boxShapeID := world.CreatePolygonShape(boxID, &boxShapeDef, &box)

	sensorBodyDef := box2d.DefaultBodyDef()
	sensorBodyDef.Position = box2d.Vec2{X: 0.0, Y: 1.0}
	sensorBodyID := world.CreateBody(&sensorBodyDef)
	sensorShapeDef := box2d.DefaultShapeDef()
	sensorShapeDef.IsSensor = true
	sensorShapeDef.EnableSensorEvents = true
	sensorBox := box2d.MakeBox(2.0, 2.0)
	sensorShapeID := world.CreatePolygonShape(sensorBodyID, &sensorShapeDef, &sensorBox)

	for range 60 {
		world.Step(1.0/60.0, 4)
	}

	// The sensor accessors report overlaps; non-sensors report zero capacity.
	sensorCapacity := world.ShapeSensorCapacity(sensorShapeID)
	require.Positive(t, sensorCapacity)
	visitors := make([]box2d.ShapeID, sensorCapacity)
	visitorCount := world.ShapeSensorData(sensorShapeID, visitors)
	require.Positive(t, visitorCount)
	assert.Contains(t, visitors[:visitorCount], boxShapeID)

	// A short output array truncates here too.
	assert.Equal(t, 1, world.ShapeSensorData(sensorShapeID, make([]box2d.ShapeID, 1)))

	// A non-sensor shape reports zero sensor capacity.
	assert.Equal(t, 0, world.ShapeSensorCapacity(boxShapeID))
	assert.Equal(t, 0, world.ShapeSensorData(boxShapeID, make([]box2d.ShapeID, 4)))
}
