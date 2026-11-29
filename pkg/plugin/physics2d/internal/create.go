package internal

import (
	"errors"
	"fmt"
	"math"

	"github.com/argus-labs/world-engine/pkg/box2d"
	"github.com/argus-labs/world-engine/pkg/plugin/physics2d/component"
)

// validateEntry validates all three authoritative physics components of an ECS entry once.
func validateEntry(e physicsEntry) error {
	if err := e.transform.Validate(); err != nil {
		return fmt.Errorf("transform: %w", err)
	}

	if err := e.velocity.Validate(); err != nil {
		return fmt.Errorf("velocity: %w", err)
	}

	if err := e.physicsBody.Validate(); err != nil {
		return fmt.Errorf("physics_body: %w", err)
	}

	return nil
}

// effectiveBox2DVelocity returns the linear and angular velocities Box2D should hold for an entity.
// Static and Manual bodies always have zero velocity in Box2D (ECS Velocity2D is gameplay
// bookkeeping for them). FixedRotation bodies always have zero angular velocity in Box2D; Box2D's
// angular lock only prevents torques from generating spin while still integrating an explicit
// value. ECS Velocity2D.Angular is preserved as a gameplay value; if FixedRotation is later
// disabled, the reconciler applies it naturally.
func effectiveBox2DVelocity(pb component.PhysicsBody2D, vel component.Velocity2D) (box2d.Vec2, float64) {
	if pb.BodyType == component.BodyTypeStatic || pb.BodyType == component.BodyTypeManual {
		return box2d.Vec2{}, 0
	}

	av := vel.Angular
	if pb.FixedRotation {
		av = 0
	}

	return box2d.Vec2{X: vel.Linear.X, Y: vel.Linear.Y}, av
}

// createBodyWithCollider validates e, creates its Box2D body, attaches all collider shapes, and
// records the trackedBody entry. If shape attachment fails, the newly created body is destroyed
// and rt.bodies is left unchanged.
func (rt *Runtime) createBodyWithCollider(e physicsEntry) error {
	if rt.world == nil {
		return errors.New("world does not exist")
	}

	if _, exists := rt.bodies[e.entityID]; exists {
		return errors.New("entity already has a body")
	}

	if err := validateEntry(e); err != nil {
		return err
	}

	pb := e.physicsBody
	linVel, angVel := effectiveBox2DVelocity(pb, e.velocity)

	def := box2d.DefaultBodyDef()
	def.Type = mapBodyType(pb.BodyType)
	def.Position = box2d.Vec2{X: e.transform.Position.X, Y: e.transform.Position.Y}
	def.Rotation = box2d.MakeRot(e.transform.Rotation)
	def.LinearVelocity = linVel
	def.AngularVelocity = angVel
	def.LinearDamping = pb.LinearDamping
	def.AngularDamping = pb.AngularDamping
	def.GravityScale = pb.GravityScale
	def.UserData = uint64(e.entityID)
	def.EnableSleep = pb.SleepingAllowed
	def.IsAwake = pb.Awake
	def.MotionLocks.AngularZ = pb.FixedRotation
	def.IsBullet = pb.Bullet
	def.IsEnabled = pb.Active

	bodyID := rt.world.CreateBody(&def)
	tb := &trackedBody{
		bodyID: bodyID,
		shadow: newShadowState(e.transform, e.velocity, pb),
	}

	if err := rt.attachColliderFixtures(tb, pb.Shapes); err != nil {
		rt.world.DestroyBody(bodyID)
		return err
	}

	rt.bodies[e.entityID] = tb

	return nil
}

// attachColliderFixtures attaches all pre-validated shapes in shapes to tb's body.
func (rt *Runtime) attachColliderFixtures(tb *trackedBody, shapes shapeSlice) error {
	for i, sh := range shapes.All() {
		if err := rt.attachShape(tb, i, sh); err != nil {
			return fmt.Errorf("shapes[%d]: %w", i, err)
		}
	}

	return nil
}

// mapBodyType maps ECS BodyType to Box2D body types. Manual maps to kinematic (ECS owns pose and
// writeback is skipped).
func mapBodyType(t component.BodyType) box2d.BodyType {
	switch t {
	case component.BodyTypeStatic:
		return box2d.StaticBody
	case component.BodyTypeDynamic:
		return box2d.DynamicBody
	case component.BodyTypeKinematic, component.BodyTypeManual:
		return box2d.KinematicBody
	default:
		return box2d.StaticBody
	}
}

// makeShapeDef builds the common Box2D shape definition. Sensor and contact events are enabled on
// every shape (Box2D ignores EnableContactEvents on sensors and requires EnableSensorEvents on
// both the sensor and the visitor).
func makeShapeDef(shapeIndex int, sh component.ColliderShape) box2d.ShapeDef {
	def := box2d.DefaultShapeDef()
	def.UserData = uint64(uint32(shapeIndex)) //nolint:gosec // shape index is small and non-negative
	def.Material.Friction = sh.Friction
	def.Material.Restitution = sh.Restitution
	def.Density = sh.Density
	def.IsSensor = sh.IsSensor
	def.EnableSensorEvents = true
	def.EnableContactEvents = true
	def.Filter.CategoryBits = sh.CategoryBits
	def.Filter.MaskBits = sh.MaskBits
	def.Filter.GroupIndex = int(sh.GroupIndex)

	return def
}

// registerShape stores sid at collider slot shapeIndex, padding earlier slots with null sentinels.
func (tb *trackedBody) registerShape(shapeIndex int, sid box2d.ShapeID) {
	for len(tb.shapes) <= shapeIndex {
		tb.shapes = append(tb.shapes, box2d.ShapeID{})
	}

	tb.shapes[shapeIndex] = sid
}

// attachShape dispatches to the Box2D shape constructor matching sh.ShapeType.
//
//nolint:funlen // Keep all shape types in one function.
func (rt *Runtime) attachShape(
	tb *trackedBody,
	shapeIndex int,
	sh component.ColliderShape,
) error {
	bodyID := tb.bodyID

	switch sh.ShapeType {
	case component.ShapeTypeCircle:
		def := makeShapeDef(shapeIndex, sh)
		circle := box2d.Circle{
			Center: box2d.Vec2{X: sh.LocalOffset.X, Y: sh.LocalOffset.Y},
			Radius: sh.Radius,
		}
		tb.registerShape(shapeIndex, rt.world.CreateCircleShape(bodyID, &def, &circle))

	case component.ShapeTypeBox:
		def := makeShapeDef(shapeIndex, sh)
		center := box2d.Vec2{X: sh.LocalOffset.X, Y: sh.LocalOffset.Y}
		rot := box2d.MakeRot(sh.LocalRotation)
		polygon := box2d.MakeOffsetBox(sh.HalfExtents.X, sh.HalfExtents.Y, center, rot)
		tb.registerShape(shapeIndex, rt.world.CreatePolygonShape(bodyID, &def, &polygon))

	case component.ShapeTypeConvexPolygon:
		src := sh.PolygonVertices()
		if len(src) < 3 {
			return errors.New("convex polygon requires at least 3 vertices")
		}

		verts := make([]box2d.Vec2, len(src))
		for i := range src {
			v := shapePointToBodySpace(src[i], sh.LocalOffset, sh.LocalRotation)
			verts[i] = box2d.Vec2{X: v.X, Y: v.Y}
		}

		hull := box2d.ComputeHull(verts)
		if hull.Count == 0 {
			return errors.New("degenerate convex polygon hull")
		}

		def := makeShapeDef(shapeIndex, sh)
		polygon := box2d.MakePolygon(&hull, 0)
		tb.registerShape(shapeIndex, rt.world.CreatePolygonShape(bodyID, &def, &polygon))

	case component.ShapeTypeStaticChain, component.ShapeTypeStaticChainLoop:
		pts := make([]box2d.Vec2, 0, sh.ChainPoints.Len())
		for p := range sh.ChainPoints.Values() {
			v := shapePointToBodySpace(p, sh.LocalOffset, sh.LocalRotation)
			pts = append(pts, box2d.Vec2{X: v.X, Y: v.Y})
		}

		def := box2d.DefaultChainDef()
		def.UserData = uint64(uint32(shapeIndex)) //nolint:gosec // shape index is small and non-negative
		def.Points = pts
		def.IsLoop = sh.ShapeType == component.ShapeTypeStaticChainLoop
		material := box2d.DefaultSurfaceMaterial()
		material.Friction = sh.Friction
		material.Restitution = sh.Restitution
		def.Materials = []box2d.SurfaceMaterial{material}
		def.Filter.CategoryBits = sh.CategoryBits
		def.Filter.MaskBits = sh.MaskBits
		def.Filter.GroupIndex = int(sh.GroupIndex)
		chainID := rt.world.CreateChain(bodyID, &def)
		tb.chains = append(tb.chains, chainID)
		// Chain slots keep a null ShapeID so per-shape mutable setters skip them.
		tb.registerShape(shapeIndex, box2d.ShapeID{})

	case component.ShapeTypeEdge:
		v1 := shapePointToBodySpace(sh.EdgeVertices[0], sh.LocalOffset, sh.LocalRotation)
		v2 := shapePointToBodySpace(sh.EdgeVertices[1], sh.LocalOffset, sh.LocalRotation)
		def := makeShapeDef(shapeIndex, sh)
		segment := box2d.Segment{
			Point1: box2d.Vec2{X: v1.X, Y: v1.Y},
			Point2: box2d.Vec2{X: v2.X, Y: v2.Y},
		}
		tb.registerShape(shapeIndex, rt.world.CreateSegmentShape(bodyID, &def, &segment))

	case component.ShapeTypeCapsule:
		c1 := shapePointToBodySpace(sh.CapsuleCenter1, sh.LocalOffset, sh.LocalRotation)
		c2 := shapePointToBodySpace(sh.CapsuleCenter2, sh.LocalOffset, sh.LocalRotation)
		def := makeShapeDef(shapeIndex, sh)
		capsule := box2d.Capsule{
			Center1: box2d.Vec2{X: c1.X, Y: c1.Y},
			Center2: box2d.Vec2{X: c2.X, Y: c2.Y},
			Radius:  sh.Radius,
		}
		tb.registerShape(shapeIndex, rt.world.CreateCapsuleShape(bodyID, &def, &capsule))

	default:
		return fmt.Errorf("unknown shape_type %d", sh.ShapeType)
	}

	return nil
}

// shapePointToBodySpace maps a point from shape-local space into body-local space using
// LocalOffset and LocalRotation (radians, CCW +Y up) on the ColliderShape.
func shapePointToBodySpace(p, offset component.Vec2, localRot float64) component.Vec2 {
	c, s := math.Cos(localRot), math.Sin(localRot)
	rx := p.X*c - p.Y*s
	ry := p.X*s + p.Y*c

	return component.Vec2{X: rx + offset.X, Y: ry + offset.Y}
}

// destroyAllShapes destroys every chain and non-chain shape on tb's body, then recomputes mass.
// Chains are destroyed first so their segment shapes are freed before enumerating remaining shapes.
func (rt *Runtime) destroyAllShapes(tb *trackedBody) {
	for _, chainID := range tb.chains {
		rt.world.DestroyChain(chainID)
	}

	tb.chains = nil

	count := rt.world.BodyShapeCount(tb.bodyID)
	if count > 0 {
		sids := make([]box2d.ShapeID, count)

		got := rt.world.BodyShapes(tb.bodyID, sids)
		for i := range got {
			rt.world.DestroyShape(sids[i], false)
		}
	}

	tb.shapes = nil

	rt.world.ApplyBodyMassFromShapes(tb.bodyID)
}
