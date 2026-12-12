// Ported to Go from Box2D v3.2.0 (https://github.com/erincatto/box2d) — file src/shape.c, src/shape.h.
//
// Public API mapping: b2Shape_GetDensity → (*World).ShapeDensity,
// b2Shape_SetDensity → (*World).SetShapeDensity, and so on (getters are
// Get-less).
//
// Deviations from upstream:
//   - The geometry union on b2Shape becomes separate fields (Go has no
//     unions); only the field selected by shapeType is meaningful.
//   - b2Shape_GetWorld / b2Chain_GetWorld are not ported: there is no world
//     registry, callers already hold the *World (see world.go).

package box2d

import "math"

// shape is the internal shape representation (upstream b2Shape).
type shape struct {
	id          int
	bodyID      int
	prevShapeID int
	nextShapeID int
	sensorIndex int
	shapeType   ShapeType
	material    SurfaceMaterial
	density     float64
	aabbMargin  float64
	aabb        AABB
	fatAABB     AABB

	localCentroid Vec2
	proxyKey      int

	filter Filter

	// User data. Deviation from upstream: the C void* becomes a uint64 so the
	// ECS wrapper can pack an entity id directly.
	userData uint64

	// Upstream union: only the member selected by shapeType is meaningful.
	capsule      Capsule
	circle       Circle
	polygon      Polygon
	segment      Segment
	chainSegment ChainSegment

	generation            uint16
	enableSensorEvents    bool
	enableContactEvents   bool
	enableCustomFiltering bool
	enableHitEvents       bool
	enablePreSolveEvents  bool
	enlargedAABB          bool
}

// chainShape is the internal chain shape representation
// (upstream b2ChainShape).
//
// Deviation from upstream: shapeIndices/count becomes a slice, and
// materialCount replaces the upstream materials slice because segment shapes
// own their SurfaceMaterial and SetChainSurfaceMaterial only needs the count
// to distinguish single-material fan-out from per-segment updates.
type chainShape struct {
	id          int
	bodyID      int
	nextChainID int

	shapeIndices  []int
	materialCount int
	generation    uint16
}

// shapeExtent holds min/max extents of a shape relative to a local center
// (upstream b2ShapeExtent).
type shapeExtent struct {
	minExtent float64
	maxExtent float64
}

// getShape returns a validated shape (upstream static b2GetShape).
func (w *World) getShape(shapeID ShapeID) *shape {
	id := int(shapeID.index1) - 1
	s := &w.shapes[id]
	assert(w.ownsToken(shapeID.world0) && s.id == id && s.generation == shapeID.generation)

	return s
}

// getChainShape returns a validated chain shape (upstream static
// b2GetChainShape).
func (w *World) getChainShape(chainID ChainID) *chainShape {
	id := int(chainID.index1) - 1
	chain := &w.chainShapes[id]
	assert(w.ownsToken(chainID.world0) && chain.id == id && chain.generation == chainID.generation)

	return chain
}

// computeShapeMargin computes the fat AABB margin for a shape (upstream
// static b2ComputeShapeMargin).
func computeShapeMargin(s *shape) float64 {
	var margin float64

	//nolint:exhaustive // ShapeTypeCount is a sentinel, not a shape type; the default case mirrors upstream.
	switch s.shapeType {
	case CapsuleShape:
		margin = mulAdd(0.5, Distance(s.capsule.Center2, s.capsule.Center1), s.capsule.Radius)

	case CircleShape:
		margin = s.circle.Radius

	case PolygonShape:
		poly := &s.polygon
		maxExtentSqr := 0.0

		count := poly.Count
		for i := range count {
			distanceSqr := DistanceSquared(poly.Vertices[i], poly.Centroid)
			maxExtentSqr = maxFloat(maxExtentSqr, distanceSqr)
		}

		margin = math.Sqrt(maxExtentSqr)

	case SegmentShape:
		margin = 0.5 * Distance(s.segment.Point1, s.segment.Point2)

	case ChainSegmentShape:
		margin = 0.5 * Distance(s.chainSegment.Segment.Point1, s.chainSegment.Segment.Point2)

	default:
		return MaxAABBMargin
	}

	return minFloat(MaxAABBMargin, AABBMarginFraction*margin)
}

// updateShapeAABBs recomputes the tight and fat AABBs of a shape (upstream
// static b2UpdateShapeAABBs).
func updateShapeAABBs(s *shape, transform Transform, proxyType BodyType) {
	// Compute a bounding box with a speculative margin
	speculativeDistance := SpeculativeDistance
	aabbMargin := s.aabbMargin

	aabb := computeShapeAABB(s, transform)
	aabb.LowerBound.X -= speculativeDistance
	aabb.LowerBound.Y -= speculativeDistance
	aabb.UpperBound.X += speculativeDistance
	aabb.UpperBound.Y += speculativeDistance
	s.aabb = aabb

	// Smaller margin for static bodies. Cannot be zero due to TOI tolerance.
	margin := aabbMargin
	if proxyType == StaticBody {
		margin = speculativeDistance
	}

	var fatAABB AABB

	fatAABB.LowerBound.X = aabb.LowerBound.X - margin
	fatAABB.LowerBound.Y = aabb.LowerBound.Y - margin
	fatAABB.UpperBound.X = aabb.UpperBound.X + margin
	fatAABB.UpperBound.Y = aabb.UpperBound.Y + margin
	s.fatAABB = fatAABB
}

// createShapeInternal allocates a shape slot, fills it, creates the
// broad-phase proxy and links the shape into the body (upstream static
// b2CreateShapeInternal).
func (w *World) createShapeInternal(b *body, transform Transform, def *ShapeDef,
	geometry any, shapeType ShapeType,
) *shape {
	shapeID := allocID(&w.shapeIDPool)

	if shapeID == len(w.shapes) {
		w.shapes = append(w.shapes, shape{})
	} else {
		assert(w.shapes[shapeID].id == NullIndex)
	}

	s := &w.shapes[shapeID]

	//nolint:exhaustive // ShapeTypeCount is a sentinel, not a shape type; the default case mirrors upstream.
	switch shapeType {
	case CapsuleShape:
		s.capsule = *geometry.(*Capsule) //nolint:errcheck // a mistyped geometry is a programmer error; the panic mirrors the upstream void* cast

	case CircleShape:
		s.circle = *geometry.(*Circle) //nolint:errcheck // a mistyped geometry is a programmer error; the panic mirrors the upstream void* cast

	case PolygonShape:
		s.polygon = *geometry.(*Polygon) //nolint:errcheck // a mistyped geometry is a programmer error; the panic mirrors the upstream void* cast

	case SegmentShape:
		s.segment = *geometry.(*Segment) //nolint:errcheck // a mistyped geometry is a programmer error; the panic mirrors the upstream void* cast

	case ChainSegmentShape:
		s.chainSegment = *geometry.(*ChainSegment) //nolint:errcheck // a mistyped geometry is a programmer error; the panic mirrors the upstream void* cast

	default:
		assert(false)
	}

	s.id = shapeID
	s.bodyID = b.id
	s.shapeType = shapeType
	s.density = def.Density
	s.material = def.Material
	s.filter = def.Filter
	s.userData = def.UserData
	s.enlargedAABB = false
	s.enableSensorEvents = def.EnableSensorEvents
	s.enableContactEvents = def.EnableContactEvents
	s.enableCustomFiltering = def.EnableCustomFiltering
	s.enableHitEvents = def.EnableHitEvents
	s.enablePreSolveEvents = def.EnablePreSolveEvents
	s.proxyKey = NullIndex
	s.localCentroid = getShapeCentroid(s)
	s.aabbMargin = computeShapeMargin(s)
	s.aabb = AABB{LowerBound: Vec2Zero, UpperBound: Vec2Zero}
	s.fatAABB = AABB{LowerBound: Vec2Zero, UpperBound: Vec2Zero}
	s.generation++

	if b.setIndex != disabledSet {
		proxyType := b.bodyType
		createShapeProxy(s, &w.broadPhase, proxyType, transform, def.InvokeContactCreation || def.IsSensor)
	}

	// Add to shape doubly linked list
	if b.headShapeID != NullIndex {
		headShape := &w.shapes[b.headShapeID]
		headShape.prevShapeID = shapeID
	}

	s.prevShapeID = NullIndex
	s.nextShapeID = b.headShapeID
	b.headShapeID = shapeID
	b.shapeCount++

	if def.IsSensor {
		s.sensorIndex = len(w.sensors)
		w.sensors = append(w.sensors, sensor{
			hits:      make([]visitor, 0, 4),
			overlaps1: make([]visitor, 0, 16),
			overlaps2: make([]visitor, 0, 16),
			shapeID:   shapeID,
		})
	} else {
		s.sensorIndex = NullIndex
	}

	w.validateSolverSets()

	return s
}

// createShape validates the definition and creates a shape on a body
// (upstream static b2CreateShape).
func (w *World) createShape(bodyID BodyID, def *ShapeDef, geometry any, shapeType ShapeType) ShapeID {
	requireInitialized(def.initialized, "ShapeDef", "DefaultShapeDef")
	requireValidDefField(IsValidFloat(def.Density), "ShapeDef", "Density",
		"must be a finite number")
	requireValidDefField(IsValidFloat(def.Material.Friction), "ShapeDef", "Material.Friction",
		"must be a finite number")
	requireValidDefField(IsValidFloat(def.Material.Restitution), "ShapeDef", "Material.Restitution",
		"must be a finite number")

	assert(def.Density >= 0.0)
	assert(def.Material.Friction >= 0.0)
	assert(def.Material.Restitution >= 0.0)
	assert(IsValidFloat(def.Material.RollingResistance) && def.Material.RollingResistance >= 0.0)
	assert(IsValidFloat(def.Material.TangentSpeed))

	if w.locked {
		assert(false)
		return ShapeID{}
	}

	b := w.getBodyFullID(bodyID)
	transform := w.getBodyTransformQuick(b)

	s := w.createShapeInternal(b, transform, def, geometry, shapeType)

	if def.UpdateBodyMass {
		w.updateBodyMassData(b)
	} else {
		b.flags |= dirtyMass
	}

	w.validateSolverSets()

	return ShapeID{index1: int32(s.id + 1), world0: bodyID.world0, generation: s.generation}
}

// CreateCircleShape creates a circle shape and attaches it to a body. The
// shape definition and geometry are fully cloned. Contacts are not created
// until the next time step (upstream b2CreateCircleShape).
func (w *World) CreateCircleShape(bodyID BodyID, def *ShapeDef, circle *Circle) ShapeID {
	return w.createShape(bodyID, def, circle, CircleShape)
}

// CreateCapsuleShape creates a capsule shape and attaches it to a body. The
// shape definition and geometry are fully cloned. Contacts are not created
// until the next time step (upstream b2CreateCapsuleShape).
func (w *World) CreateCapsuleShape(bodyID BodyID, def *ShapeDef, capsule *Capsule) ShapeID {
	lengthSqr := DistanceSquared(capsule.Center1, capsule.Center2)
	if lengthSqr <= LinearSlop*LinearSlop {
		return ShapeID{}
	}

	return w.createShape(bodyID, def, capsule, CapsuleShape)
}

// CreatePolygonShape creates a polygon shape and attaches it to a body. The
// shape definition and geometry are fully cloned. Contacts are not created
// until the next time step (upstream b2CreatePolygonShape).
func (w *World) CreatePolygonShape(bodyID BodyID, def *ShapeDef, polygon *Polygon) ShapeID {
	// Public API precondition: the polygon is cloned into the world and then
	// indexed by Count from the collision, mass and debug-draw code every step.
	// Reject a hand-built Polygon here rather than panicking inside a later
	// World.Step. MakePolygon and MakeBox already guarantee this range;
	// ComputeHull/ValidateHull only constrain the hull, not a Polygon literal.
	requireValidPolygonShapeCount(polygon)

	assert(IsValidFloat(polygon.Radius) && polygon.Radius >= 0.0)

	return w.createShape(bodyID, def, polygon, PolygonShape)
}

// CreateSegmentShape creates a line segment shape and attaches it to a body.
// The shape definition and geometry are fully cloned. Contacts are not
// created until the next time step (upstream b2CreateSegmentShape).
func (w *World) CreateSegmentShape(bodyID BodyID, def *ShapeDef, segment *Segment) ShapeID {
	lengthSqr := DistanceSquared(segment.Point1, segment.Point2)
	if lengthSqr <= LinearSlop*LinearSlop {
		assert(false)
		return ShapeID{}
	}

	return w.createShape(bodyID, def, segment, SegmentShape)
}

// destroyShapeInternal destroys a shape on a body. This doesn't need to be
// called when destroying a body (upstream static b2DestroyShapeInternal).
//

func (w *World) destroyShapeInternal(s *shape, b *body, wakeBodies bool) {
	shapeID := s.id

	// Remove the shape from the body's doubly linked list.
	if s.prevShapeID != NullIndex {
		prevShape := &w.shapes[s.prevShapeID]
		prevShape.nextShapeID = s.nextShapeID
	}

	if s.nextShapeID != NullIndex {
		nextShape := &w.shapes[s.nextShapeID]
		nextShape.prevShapeID = s.prevShapeID
	}

	if shapeID == b.headShapeID {
		b.headShapeID = s.nextShapeID
	}

	b.shapeCount--

	// Remove from broad-phase.
	destroyShapeProxy(s, &w.broadPhase)

	// Destroy any contacts associated with the shape.
	contactKey := b.headContactKey
	for contactKey != NullIndex {
		contactID := contactKey >> 1
		edgeIndex := contactKey & 1

		c := &w.contacts[contactID]
		contactKey = c.edges[edgeIndex].nextKey

		if c.shapeIDA == shapeID || c.shapeIDB == shapeID {
			w.destroyContact(c, wakeBodies)
		}
	}

	if s.sensorIndex != NullIndex {
		sen := &w.sensors[s.sensorIndex]
		for i := range sen.overlaps2 {
			ref := &sen.overlaps2[i]
			event := SensorEndTouchEvent{
				SensorShapeID: ShapeID{
					index1:     int32(shapeID + 1),
					world0:     w.worldID,
					generation: s.generation,
				},
				VisitorShapeID: ShapeID{
					index1:     int32(ref.shapeID + 1),
					world0:     w.worldID,
					generation: ref.generation,
				},
			}

			w.sensorEndEvents[w.endEventArrayIndex] = append(w.sensorEndEvents[w.endEventArrayIndex], event)
		}

		// Destroy sensor
		sen.hits = nil
		sen.overlaps1 = nil
		sen.overlaps2 = nil

		movedIndex := removeSwap(&w.sensors, s.sensorIndex)
		if movedIndex != NullIndex {
			// Fixup moved sensor
			movedSensor := &w.sensors[s.sensorIndex]
			otherSensorShape := &w.shapes[movedSensor.shapeID]
			otherSensorShape.sensorIndex = s.sensorIndex
		}
	}

	// Return shape to free list.
	freeID(&w.shapeIDPool, shapeID)

	s.id = NullIndex

	w.validateSolverSets()
}

// DestroyShape destroys a shape. You may defer the body mass update which can
// improve performance if several shapes on a body are destroyed at once
// (upstream b2DestroyShape).
func (w *World) DestroyShape(shapeID ShapeID, updateBodyMass bool) {
	if w.locked {
		assert(false)
		return
	}

	// Reject an id minted by another world (see DestroyBody).
	if !w.ownsToken(shapeID.world0) {
		assert(false)
		return
	}

	s := w.getShape(shapeID)

	// Cannot destroy a chain segment that has a parent chain shape.
	if s.shapeType == ChainSegmentShape && s.chainSegment.ChainID != NullIndex {
		assert(false)
		return
	}

	// need to wake bodies because this might be a static body
	wakeBodies := true
	b := &w.bodies[s.bodyID]
	w.destroyShapeInternal(s, b, wakeBodies)

	if updateBodyMass {
		w.updateBodyMassData(b)
	}
}

// CreateChain creates a chain shape (upstream b2CreateChain).
func (w *World) CreateChain(bodyID BodyID, def *ChainDef) ChainID {
	requireInitialized(def.initialized, "ChainDef", "DefaultChainDef")
	assert(len(def.Points) >= 4)
	assert(len(def.Materials) == 1 || len(def.Materials) == len(def.Points))

	if w.locked {
		assert(false)
		return ChainID{}
	}

	b := w.getBodyFullID(bodyID)
	transform := w.getBodyTransformQuick(b)

	chainID := allocID(&w.chainIDPool)

	if chainID == len(w.chainShapes) {
		w.chainShapes = append(w.chainShapes, chainShape{})
	} else {
		assert(w.chainShapes[chainID].id == NullIndex)
	}

	chain := &w.chainShapes[chainID]

	chain.id = chainID
	chain.bodyID = b.id
	chain.nextChainID = b.headChainID
	chain.generation++

	materialCount := len(def.Materials)
	chain.materialCount = materialCount

	for i := range materialCount {
		material := &def.Materials[i]
		assert(IsValidFloat(material.Friction) && material.Friction >= 0.0)
		assert(IsValidFloat(material.Restitution) && material.Restitution >= 0.0)
		assert(IsValidFloat(material.RollingResistance) && material.RollingResistance >= 0.0)
		assert(IsValidFloat(material.TangentSpeed))
	}

	b.headChainID = chainID

	shapeDef := DefaultShapeDef()
	shapeDef.UserData = def.UserData
	shapeDef.Filter = def.Filter
	shapeDef.EnableSensorEvents = def.EnableSensorEvents
	shapeDef.EnableContactEvents = false
	shapeDef.EnableHitEvents = false

	points := def.Points
	n := len(points)

	if def.IsLoop {
		chain.shapeIndices = make([]int, n)

		var cs ChainSegment

		prevIndex := n - 1
		for i := range n - 2 {
			cs.Ghost1 = points[prevIndex]
			cs.Segment.Point1 = points[i]
			cs.Segment.Point2 = points[i+1]
			cs.Ghost2 = points[i+2]
			cs.ChainID = chainID
			prevIndex = i

			materialIndex := 0
			if materialCount != 1 {
				materialIndex = i
			}

			shapeDef.Material = def.Materials[materialIndex]

			s := w.createShapeInternal(b, transform, &shapeDef, &cs, ChainSegmentShape)
			chain.shapeIndices[i] = s.id
		}

		{
			cs.Ghost1 = points[n-3]
			cs.Segment.Point1 = points[n-2]
			cs.Segment.Point2 = points[n-1]
			cs.Ghost2 = points[0]
			cs.ChainID = chainID

			materialIndex := 0
			if materialCount != 1 {
				materialIndex = n - 2
			}

			shapeDef.Material = def.Materials[materialIndex]

			s := w.createShapeInternal(b, transform, &shapeDef, &cs, ChainSegmentShape)
			chain.shapeIndices[n-2] = s.id
		}

		{
			cs.Ghost1 = points[n-2]
			cs.Segment.Point1 = points[n-1]
			cs.Segment.Point2 = points[0]
			cs.Ghost2 = points[1]
			cs.ChainID = chainID

			materialIndex := 0
			if materialCount != 1 {
				materialIndex = n - 1
			}

			shapeDef.Material = def.Materials[materialIndex]

			s := w.createShapeInternal(b, transform, &shapeDef, &cs, ChainSegmentShape)
			chain.shapeIndices[n-1] = s.id
		}
	} else {
		chain.shapeIndices = make([]int, n-3)

		var cs ChainSegment

		for i := range n - 3 {
			cs.Ghost1 = points[i]
			cs.Segment.Point1 = points[i+1]
			cs.Segment.Point2 = points[i+2]
			cs.Ghost2 = points[i+3]
			cs.ChainID = chainID

			// Material is associated with leading point of solid segment
			materialIndex := 0
			if materialCount != 1 {
				materialIndex = i + 1
			}

			shapeDef.Material = def.Materials[materialIndex]

			s := w.createShapeInternal(b, transform, &shapeDef, &cs, ChainSegmentShape)
			chain.shapeIndices[i] = s.id
		}
	}

	return ChainID{index1: int32(chainID + 1), world0: w.worldID, generation: chain.generation}
}

// freeChainData releases the shape index slice of a chain
// (upstream b2FreeChainData).
func freeChainData(chain *chainShape) {
	chain.shapeIndices = nil
	chain.materialCount = 0
}

// DestroyChain destroys a chain shape (upstream b2DestroyChain).
func (w *World) DestroyChain(chainID ChainID) {
	if w.locked {
		assert(false)
		return
	}

	// Reject an id minted by another world (see DestroyBody).
	if !w.ownsToken(chainID.world0) {
		assert(false)
		return
	}

	chain := w.getChainShape(chainID)

	b := &w.bodies[chain.bodyID]

	// Remove the chain from the body's singly linked list.
	chainIDPtr := &b.headChainID
	found := false

	for *chainIDPtr != NullIndex {
		if *chainIDPtr == chain.id {
			*chainIDPtr = chain.nextChainID
			found = true

			break
		}

		chainIDPtr = &w.chainShapes[*chainIDPtr].nextChainID
	}

	assert(found)

	if !found {
		return
	}

	count := len(chain.shapeIndices)
	for i := range count {
		shapeID := chain.shapeIndices[i]
		s := &w.shapes[shapeID]
		wakeBodies := true
		w.destroyShapeInternal(s, b, wakeBodies)
	}

	freeChainData(chain)

	// Return chain to free list.
	freeID(&w.chainIDPool, chain.id)
	chain.id = NullIndex

	w.validateSolverSets()
}

// ChainSegmentCount returns the number of segments on this chain shape
// (upstream b2Chain_GetSegmentCount).
func (w *World) ChainSegmentCount(chainID ChainID) int {
	w.panicIfPoisoned()

	if w.locked {
		assert(false)
		return 0
	}

	chain := w.getChainShape(chainID)

	return len(chain.shapeIndices)
}

// ChainSegments fills segmentArray with the shape ids of the chain segments,
// up to len(segmentArray), and returns the number of ids stored
// (upstream b2Chain_GetSegments).
func (w *World) ChainSegments(chainID ChainID, segmentArray []ShapeID) int {
	w.panicIfPoisoned()

	if w.locked {
		assert(false)
		return 0
	}

	chain := w.getChainShape(chainID)

	count := minInt(len(chain.shapeIndices), len(segmentArray))
	for i := range count {
		shapeID := chain.shapeIndices[i]
		s := &w.shapes[shapeID]
		segmentArray[i] = ShapeID{index1: int32(shapeID + 1), world0: chainID.world0, generation: s.generation}
	}

	return count
}

// computeShapeAABB computes the AABB of a shape under a transform (upstream
// b2ComputeShapeAABB).
func computeShapeAABB(s *shape, xf Transform) AABB {
	//nolint:exhaustive // ShapeTypeCount is a sentinel, not a shape type; the default case mirrors upstream.
	switch s.shapeType {
	case CapsuleShape:
		return ComputeCapsuleAABB(&s.capsule, xf)
	case CircleShape:
		return ComputeCircleAABB(&s.circle, xf)
	case PolygonShape:
		return ComputePolygonAABB(&s.polygon, xf)
	case SegmentShape:
		return ComputeSegmentAABB(&s.segment, xf)
	case ChainSegmentShape:
		return ComputeSegmentAABB(&s.chainSegment.Segment, xf)
	default:
		assert(false)
		return AABB{LowerBound: xf.P, UpperBound: xf.P}
	}
}

// getShapeCentroid returns the local centroid of a shape (upstream
// b2GetShapeCentroid).
func getShapeCentroid(s *shape) Vec2 {
	//nolint:exhaustive // ShapeTypeCount is a sentinel, not a shape type; the default case mirrors upstream.
	switch s.shapeType {
	case CapsuleShape:
		return Lerp(s.capsule.Center1, s.capsule.Center2, 0.5)
	case CircleShape:
		return s.circle.Center
	case PolygonShape:
		return s.polygon.Centroid
	case SegmentShape:
		return Lerp(s.segment.Point1, s.segment.Point2, 0.5)
	case ChainSegmentShape:
		return Lerp(s.chainSegment.Segment.Point1, s.chainSegment.Segment.Point2, 0.5)
	default:
		return Vec2Zero
	}
}

// computeShapeMass computes the mass data of a shape from its geometry and
// density (upstream b2ComputeShapeMass).
func computeShapeMass(s *shape) MassData {
	//nolint:exhaustive // ShapeTypeCount is a sentinel, not a shape type; the default case mirrors upstream.
	switch s.shapeType {
	case CapsuleShape:
		return ComputeCapsuleMass(&s.capsule, s.density)
	case CircleShape:
		return ComputeCircleMass(&s.circle, s.density)
	case PolygonShape:
		return ComputePolygonMass(&s.polygon, s.density)
	default:
		return MassData{}
	}
}

// computeShapeExtent computes the min/max extents of a shape relative to a
// local center (upstream b2ComputeShapeExtent).
func computeShapeExtent(s *shape, localCenter Vec2) shapeExtent {
	extent := shapeExtent{}

	//nolint:exhaustive // ShapeTypeCount is a sentinel, not a shape type; the default case mirrors upstream.
	switch s.shapeType {
	case CapsuleShape:
		radius := s.capsule.Radius
		extent.minExtent = radius
		c1 := Sub(s.capsule.Center1, localCenter)
		c2 := Sub(s.capsule.Center2, localCenter)
		extent.maxExtent = math.Sqrt(maxFloat(LengthSquared(c1), LengthSquared(c2))) + radius

	case CircleShape:
		radius := s.circle.Radius
		extent.minExtent = radius
		extent.maxExtent = Length(Sub(s.circle.Center, localCenter)) + radius

	case PolygonShape:
		poly := &s.polygon
		minExtent := Huge
		maxExtentSqr := 0.0

		count := poly.Count
		for i := range count {
			v := poly.Vertices[i]
			planeOffset := Dot(poly.Normals[i], Sub(v, poly.Centroid))
			minExtent = minFloat(minExtent, planeOffset)

			distanceSqr := LengthSquared(Sub(v, localCenter))
			maxExtentSqr = maxFloat(maxExtentSqr, distanceSqr)
		}

		extent.minExtent = minExtent + poly.Radius
		extent.maxExtent = math.Sqrt(maxExtentSqr) + poly.Radius

	case SegmentShape:
		extent.minExtent = 0.0
		c1 := Sub(s.segment.Point1, localCenter)
		c2 := Sub(s.segment.Point2, localCenter)
		extent.maxExtent = math.Sqrt(maxFloat(LengthSquared(c1), LengthSquared(c2)))

	case ChainSegmentShape:
		extent.minExtent = 0.0
		c1 := Sub(s.chainSegment.Segment.Point1, localCenter)
		c2 := Sub(s.chainSegment.Segment.Point2, localCenter)
		extent.maxExtent = math.Sqrt(maxFloat(LengthSquared(c1), LengthSquared(c2)))

	default:
	}

	return extent
}

// rayCastShape casts a ray against a shape in local space and converts the
// result to world space (upstream b2RayCastShape).
func rayCastShape(input *RayCastInput, s *shape, transform Transform) CastOutput {
	localInput := *input
	localInput.Origin = InvTransformPoint(transform, input.Origin)
	localInput.Translation = InvRotateVector(transform.Q, input.Translation)

	output := CastOutput{}
	//nolint:exhaustive // ShapeTypeCount is a sentinel, not a shape type; the default case mirrors upstream.
	switch s.shapeType {
	case CapsuleShape:
		output = RayCastCapsule(&s.capsule, &localInput)
	case CircleShape:
		output = RayCastCircle(&s.circle, &localInput)
	case PolygonShape:
		output = RayCastPolygon(&s.polygon, &localInput)
	case SegmentShape:
		output = RayCastSegment(&s.segment, &localInput, false)
	case ChainSegmentShape:
		output = RayCastSegment(&s.chainSegment.Segment, &localInput, true)
	default:
		return output
	}

	output.Point = TransformPoint(transform, output.Point)
	output.Normal = RotateVector(transform.Q, output.Normal)

	return output
}

// shapeCastShape casts a shape proxy against a shape in local space and
// converts the result to world space (upstream b2ShapeCastShape).
func shapeCastShape(input *ShapeCastInput, s *shape, transform Transform) CastOutput {
	output := CastOutput{}

	if input.Proxy.Count == 0 {
		return output
	}

	localInput := *input

	for i := range localInput.Proxy.Count {
		localInput.Proxy.Points[i] = InvTransformPoint(transform, input.Proxy.Points[i])
	}

	localInput.Translation = InvRotateVector(transform.Q, input.Translation)

	//nolint:exhaustive // ShapeTypeCount is a sentinel, not a shape type; the default case mirrors upstream.
	switch s.shapeType {
	case CapsuleShape:
		output = ShapeCastCapsule(&s.capsule, &localInput)
	case CircleShape:
		output = ShapeCastCircle(&s.circle, &localInput)
	case PolygonShape:
		output = ShapeCastPolygon(&s.polygon, &localInput)
	case SegmentShape:
		output = ShapeCastSegment(&s.segment, &localInput)
	case ChainSegmentShape:
		// Check for back side collision
		approximateCentroid := localInput.Proxy.Points[0]
		for i := 1; i < localInput.Proxy.Count; i++ {
			approximateCentroid = Add(approximateCentroid, localInput.Proxy.Points[i])
		}

		approximateCentroid = MulSV(1.0/float64(localInput.Proxy.Count), approximateCentroid)

		edge := Sub(s.chainSegment.Segment.Point2, s.chainSegment.Segment.Point1)
		r := Sub(approximateCentroid, s.chainSegment.Segment.Point1)

		if Cross(r, edge) < 0.0 {
			// Shape cast starts behind
			return output
		}

		output = ShapeCastSegment(&s.chainSegment.Segment, &localInput)
	default:
		return output
	}

	output.Point = TransformPoint(transform, output.Point)
	output.Normal = RotateVector(transform.Q, output.Normal)

	return output
}

// createShapeProxy creates the broad-phase proxy for a shape (upstream
// b2CreateShapeProxy).
func createShapeProxy(s *shape, bp *broadPhase, proxyType BodyType, transform Transform, forcePairCreation bool) {
	assert(s.proxyKey == NullIndex)

	updateShapeAABBs(s, transform, proxyType)

	// Create proxies in the broad-phase.
	s.proxyKey = bp.createProxy(proxyType, s.fatAABB, s.filter.CategoryBits, s.id, forcePairCreation)
	assert(proxyKeyType(s.proxyKey) < BodyTypeCount)
}

// destroyShapeProxy destroys the broad-phase proxy of a shape (upstream
// b2DestroyShapeProxy).
func destroyShapeProxy(s *shape, bp *broadPhase) {
	if s.proxyKey != NullIndex {
		bp.destroyProxy(s.proxyKey)
		s.proxyKey = NullIndex
	}
}

// makeShapeDistanceProxy builds a GJK distance proxy from a shape (upstream
// b2MakeShapeDistanceProxy).
func makeShapeDistanceProxy(s *shape) ShapeProxy {
	//nolint:exhaustive // ShapeTypeCount is a sentinel, not a shape type; the default case mirrors upstream.
	switch s.shapeType {
	case CapsuleShape:
		return MakeProxy([]Vec2{s.capsule.Center1, s.capsule.Center2}, 2, s.capsule.Radius)
	case CircleShape:
		return MakeProxy([]Vec2{s.circle.Center}, 1, s.circle.Radius)
	case PolygonShape:
		return MakeProxy(s.polygon.Vertices[:], s.polygon.Count, s.polygon.Radius)
	case SegmentShape:
		return MakeProxy([]Vec2{s.segment.Point1, s.segment.Point2}, 2, 0.0)
	case ChainSegmentShape:
		return MakeProxy([]Vec2{s.chainSegment.Segment.Point1, s.chainSegment.Segment.Point2}, 2, 0.0)
	default:
		assert(false)
		return ShapeProxy{}
	}
}

// ShapeBody returns the id of the body that a shape is attached to
// (upstream b2Shape_GetBody).
func (w *World) ShapeBody(shapeID ShapeID) BodyID {
	s := w.getShape(shapeID)
	return w.makeBodyID(s.bodyID)
}

// ShapeUserData returns the user data stored on a shape
// (upstream b2Shape_GetUserData).
func (w *World) ShapeUserData(shapeID ShapeID) uint64 {
	s := w.getShape(shapeID)
	return s.userData
}

// IsShapeSensor reports whether a shape is a sensor
// (upstream b2Shape_IsSensor).
func (w *World) IsShapeSensor(shapeID ShapeID) bool {
	s := w.getShape(shapeID)
	return s.sensorIndex != NullIndex
}

// ShapeTestPoint tests a point for overlap with a shape
// (upstream b2Shape_TestPoint).
func (w *World) ShapeTestPoint(shapeID ShapeID, point Vec2) bool {
	s := w.getShape(shapeID)

	transform := w.getBodyTransform(s.bodyID)
	localPoint := InvTransformPoint(transform, point)

	//nolint:exhaustive // ShapeTypeCount is a sentinel, not a shape type; the default case mirrors upstream.
	switch s.shapeType {
	case CapsuleShape:
		return PointInCapsule(&s.capsule, localPoint)

	case CircleShape:
		return PointInCircle(&s.circle, localPoint)

	case PolygonShape:
		return PointInPolygon(&s.polygon, localPoint)

	default:
		return false
	}
}

// SetShapeDensity sets the mass density of a shape, usually in kg/m^2. This
// will optionally update the mass properties on the parent body
// (upstream b2Shape_SetDensity).
func (w *World) SetShapeDensity(shapeID ShapeID, density float64, updateBodyMass bool) {
	assert(IsValidFloat(density) && density >= 0.0)

	if w.locked {
		assert(false)
		return
	}

	s := w.getShape(shapeID)
	if density == s.density {
		// early return to avoid expensive function
		return
	}

	s.density = density

	if updateBodyMass {
		b := &w.bodies[s.bodyID]
		w.updateBodyMassData(b)
	}
}

// ShapeDensity returns the density of a shape, usually in kg/m^2
// (upstream b2Shape_GetDensity).
func (w *World) ShapeDensity(shapeID ShapeID) float64 {
	s := w.getShape(shapeID)
	return s.density
}

// SetShapeFriction sets the friction on a shape
// (upstream b2Shape_SetFriction).
func (w *World) SetShapeFriction(shapeID ShapeID, friction float64) {
	assert(IsValidFloat(friction) && friction >= 0.0)

	assert(!w.locked)

	if w.locked {
		return
	}

	s := w.getShape(shapeID)
	s.material.Friction = friction
}

// ShapeFriction returns the friction of a shape
// (upstream b2Shape_GetFriction).
func (w *World) ShapeFriction(shapeID ShapeID) float64 {
	s := w.getShape(shapeID)
	return s.material.Friction
}

// SetShapeRestitution sets the shape restitution (bounciness)
// (upstream b2Shape_SetRestitution).
func (w *World) SetShapeRestitution(shapeID ShapeID, restitution float64) {
	assert(IsValidFloat(restitution) && restitution >= 0.0)

	assert(!w.locked)

	if w.locked {
		return
	}

	s := w.getShape(shapeID)
	s.material.Restitution = restitution
}

// ShapeRestitution returns the restitution of a shape
// (upstream b2Shape_GetRestitution).
func (w *World) ShapeRestitution(shapeID ShapeID) float64 {
	s := w.getShape(shapeID)
	return s.material.Restitution
}

// ShapeFilter returns the shape filter (upstream b2Shape_GetFilter).
func (w *World) ShapeFilter(shapeID ShapeID) Filter {
	s := w.getShape(shapeID)
	return s.filter
}

// resetProxy destroys contacts on a shape and refreshes or recreates its
// broad-phase proxy (upstream static b2ResetProxy).
func (w *World) resetProxy(s *shape, wakeBodies, destroyProxy bool) {
	b := &w.bodies[s.bodyID]

	shapeID := s.id

	// destroy all contacts associated with this shape
	contactKey := b.headContactKey
	for contactKey != NullIndex {
		contactID := contactKey >> 1
		edgeIndex := contactKey & 1

		c := &w.contacts[contactID]
		contactKey = c.edges[edgeIndex].nextKey

		if c.shapeIDA == shapeID || c.shapeIDB == shapeID {
			w.destroyContact(c, wakeBodies)
		}
	}

	transform := w.getBodyTransformQuick(b)

	if s.proxyKey != NullIndex {
		proxyType := proxyKeyType(s.proxyKey)
		updateShapeAABBs(s, transform, proxyType)

		if destroyProxy {
			w.broadPhase.destroyProxy(s.proxyKey)

			forcePairCreation := true
			s.proxyKey = w.broadPhase.createProxy(proxyType, s.fatAABB, s.filter.CategoryBits, shapeID,
				forcePairCreation)
		} else {
			w.broadPhase.moveProxy(s.proxyKey, s.fatAABB)
		}
	} else {
		proxyType := b.bodyType
		updateShapeAABBs(s, transform, proxyType)
	}

	w.validateSolverSets()
}

// SetShapeFilter sets the current filter. This is almost as expensive as
// recreating the shape. This may cause contacts to be immediately destroyed.
// However contacts are not created until the next world step. Sensor overlap
// state is also not updated until the next world step
// (upstream b2Shape_SetFilter).
func (w *World) SetShapeFilter(shapeID ShapeID, filter Filter) {
	if w.locked {
		assert(false)
		return
	}

	s := w.getShape(shapeID)
	if filter.MaskBits == s.filter.MaskBits && filter.CategoryBits == s.filter.CategoryBits &&
		filter.GroupIndex == s.filter.GroupIndex {
		return
	}

	// If the category bits change, the proxy needs to be destroyed because it
	// affects the tree sorting.
	destroyProxy := filter.CategoryBits != s.filter.CategoryBits

	s.filter = filter

	// need to wake bodies because a filter change may destroy contacts
	wakeBodies := true
	w.resetProxy(s, wakeBodies, destroyProxy)

	// note: this does not immediately update sensor overlaps. Instead sensor
	// overlaps are updated the next time step
}

// SetChainSurfaceMaterial sets the material on a chain shape at the given
// index (upstream b2Chain_SetSurfaceMaterial). A single-material chain takes
// index 0 and applies the material to every segment. Otherwise materialIndex
// is a solid-segment index in ChainSegments order, in [0, ChainSegmentCount).
// An index outside that range panics in every build.
//
// Deviation from upstream: the setter comes from upstream af12713, which
// indexed segments by material index and asserted
// materialCount == segment count. That holds for loops, but an open chain of
// n points keeps n materials for n-3 solid segments (segment i takes
// ChainDef.Materials[i+1]), so every per-point update on an open chain
// tripped the assert. The segment-index bound follows upstream #1107, which
// bounds the index by the segment count. #1107 also moved single-material
// fan-out to b2Chain_SetAllSurfaceMaterials; this port keeps the fan-out at
// index 0 on purpose, because physics2d callers rely on it.
func (w *World) SetChainSurfaceMaterial(chainID ChainID, material SurfaceMaterial, materialIndex int) {
	if w.locked {
		assert(false)
		return
	}

	chain := w.getChainShape(chainID)
	count := len(chain.shapeIndices)

	indexLimit := count
	if chain.materialCount == 1 {
		indexLimit = 1
	}

	if materialIndex < 0 || materialIndex >= indexLimit {
		panic("box2d: chain material index out of range")
	}

	if chain.materialCount == 1 {
		for i := range count {
			shapeID := chain.shapeIndices[i]
			s := &w.shapes[shapeID]
			s.material = material
		}
	} else {
		shapeID := chain.shapeIndices[materialIndex]
		s := &w.shapes[shapeID]
		s.material = material
	}
}

// ShapeSensorCapacity returns the maximum capacity required for retrieving
// all the overlapped shapes on a sensor shape. This returns 0 if the provided
// shape is not a sensor (upstream b2Shape_GetSensorCapacity).
func (w *World) ShapeSensorCapacity(shapeID ShapeID) int {
	w.panicIfPoisoned()

	if w.locked {
		assert(false)
		return 0
	}

	s := w.getShape(shapeID)
	if s.sensorIndex == NullIndex {
		return 0
	}

	sen := &w.sensors[s.sensorIndex]

	return len(sen.overlaps2)
}

// ShapeSensorData fills visitorIDs with the overlapped shapes for a sensor
// shape, up to len(visitorIDs), and returns the number of ids stored.
// Overlaps may contain destroyed shapes so use IsShapeValid to confirm each
// overlap (upstream b2Shape_GetSensorData).
func (w *World) ShapeSensorData(shapeID ShapeID, visitorIDs []ShapeID) int {
	w.panicIfPoisoned()

	if w.locked {
		assert(false)
		return 0
	}

	s := w.getShape(shapeID)
	if s.sensorIndex == NullIndex {
		return 0
	}

	sen := &w.sensors[s.sensorIndex]

	count := minInt(len(sen.overlaps2), len(visitorIDs))

	refs := sen.overlaps2
	for i := range count {
		visitorIDs[i] = ShapeID{
			index1:     int32(refs[i].shapeID + 1),
			world0:     shapeID.world0,
			generation: refs[i].generation,
		}
	}

	return count
}

// getShapeRadius returns the round radius of a shape (upstream
// b2GetShapeRadius).
func getShapeRadius(s *shape) float64 {
	//nolint:exhaustive // ShapeTypeCount is a sentinel, not a shape type; the default case mirrors upstream.
	switch s.shapeType {
	case CapsuleShape:
		return s.capsule.Radius
	case CircleShape:
		return s.circle.Radius
	case PolygonShape:
		return s.polygon.Radius
	default:
		return 0.0
	}
}

// shouldShapesCollide reports whether two shape filters allow collision
// (upstream b2ShouldShapesCollide).
func shouldShapesCollide(filterA, filterB Filter) bool {
	if filterA.GroupIndex == filterB.GroupIndex && filterA.GroupIndex != 0 {
		return filterA.GroupIndex > 0
	}

	return filterA.MaskBits&filterB.CategoryBits != 0 && filterA.CategoryBits&filterB.MaskBits != 0
}

// shouldQueryCollide reports whether a query filter allows collision with a
// shape filter (upstream b2ShouldQueryCollide).
func shouldQueryCollide(shapeFilter Filter, queryFilter QueryFilter) bool {
	return shapeFilter.CategoryBits&queryFilter.MaskBits != 0 && shapeFilter.MaskBits&queryFilter.CategoryBits != 0
}
