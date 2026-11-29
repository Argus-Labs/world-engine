package internal

import (
	"github.com/argus-labs/world-engine/pkg/immutable"
	"github.com/argus-labs/world-engine/pkg/plugin/physics2d/component"
)

// shapeSlice is the compound collider list carried by PhysicsBody2D.
type shapeSlice = immutable.Slice[component.ColliderShape]

// shadowState is a snapshot of the ECS physics components last applied to Box2D for one entity.
// It is a plain struct copy: immutable.Slice never mutates shared storage, so later edits to live
// components cannot affect the shadow.
type shadowState struct {
	transform   component.Transform2D
	velocity    component.Velocity2D
	physicsBody component.PhysicsBody2D
}

func newShadowState(
	t component.Transform2D,
	v component.Velocity2D,
	pb component.PhysicsBody2D,
) shadowState {
	return shadowState{
		transform:   t,
		velocity:    v,
		physicsBody: pb,
	}
}

func (s shadowState) transformDiffer(t component.Transform2D) bool {
	return !vec2Equal(s.transform.Position, t.Position) || s.transform.Rotation != t.Rotation
}

func (s shadowState) velocityDiffer(v component.Velocity2D) bool {
	return !vec2Equal(s.velocity.Linear, v.Linear) || s.velocity.Angular != v.Angular
}

func (s shadowState) bodyParamsDiffer(p component.PhysicsBody2D) bool {
	return s.physicsBody.BodyType != p.BodyType ||
		s.physicsBody.LinearDamping != p.LinearDamping ||
		s.physicsBody.AngularDamping != p.AngularDamping ||
		s.physicsBody.GravityScale != p.GravityScale ||
		s.physicsBody.Active != p.Active ||
		s.physicsBody.Awake != p.Awake ||
		s.physicsBody.SleepingAllowed != p.SleepingAllowed ||
		s.physicsBody.Bullet != p.Bullet ||
		s.physicsBody.FixedRotation != p.FixedRotation
}

// shapeDiff classifies how a body's collider slice changed relative to its shadow.
type shapeDiff uint8

const (
	shapesUnchanged shapeDiff = iota
	shapesMutableOnly
	shapesStructural
)

// classifyShapeDiff classifies changes between prev and live in a single pass.
// EqualFunc short-circuits in O(1) when prev and live share immutable backing storage
// (the steady state on every unchanged tick).
func classifyShapeDiff(prev, live shapeSlice) shapeDiff {
	if prev.Len() != live.Len() {
		return shapesStructural
	}

	if prev.EqualFunc(live, colliderShapeDeepEqual) {
		return shapesUnchanged
	}

	for i, liveShape := range live.All() {
		if !colliderShapeStructuralEqual(prev.At(i), liveShape) {
			return shapesStructural
		}
	}

	return shapesMutableOnly
}

func colliderShapeDeepEqual(a, b component.ColliderShape) bool {
	return colliderShapeStructuralEqual(a, b) && colliderShapeMutableFieldsEqual(a, b)
}

// colliderShapeStructuralEqual reports whether two shapes match on every field that requires
// recreating the Box2D fixture: shape type, IsSensor (immutable in Box2D v3), local transform,
// and geometry.
func colliderShapeStructuralEqual(a, b component.ColliderShape) bool {
	return a.ShapeType == b.ShapeType &&
		a.IsSensor == b.IsSensor &&
		vec2Equal(a.LocalOffset, b.LocalOffset) &&
		a.LocalRotation == b.LocalRotation &&
		a.Radius == b.Radius &&
		vec2Equal(a.HalfExtents, b.HalfExtents) &&
		vec2Equal(a.CapsuleCenter1, b.CapsuleCenter1) &&
		vec2Equal(a.CapsuleCenter2, b.CapsuleCenter2) &&
		polygonVerticesEqual(a, b) &&
		immutable.Equal(a.ChainPoints, b.ChainPoints) &&
		a.EdgeVertices == b.EdgeVertices
}

// colliderShapeMutableFieldsEqual compares per-shape fields that Box2D can update in place
// without recreating the fixture: friction, restitution, density, and filter bits.
func colliderShapeMutableFieldsEqual(a, b component.ColliderShape) bool {
	return a.Friction == b.Friction &&
		a.Restitution == b.Restitution &&
		a.Density == b.Density &&
		a.CategoryBits == b.CategoryBits &&
		a.MaskBits == b.MaskBits &&
		a.GroupIndex == b.GroupIndex
}

// polygonVerticesEqual compares the live polygon prefix, Vertices[:VertexCount], and nothing past
// it. Slots beyond the count are not geometry, so comparing the whole array would report a change
// Box2D would not see. The count is clamped because this runs before Validate on reconcile.
func polygonVerticesEqual(a, b component.ColliderShape) bool {
	if a.VertexCount != b.VertexCount {
		return false
	}

	for i := range min(a.VertexCount, component.MaxPolygonVertices) {
		if !vec2Equal(a.Vertices[i], b.Vertices[i]) {
			return false
		}
	}

	return true
}

func vec2Equal(a, b component.Vec2) bool {
	return a.X == b.X && a.Y == b.Y
}
