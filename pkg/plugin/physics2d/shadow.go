package physics2d

import (
	"slices"

	"github.com/argus-labs/world-engine/pkg/plugin/physics2d/component"
)

// shapeSlice is the compound collider list carried by PhysicsBody2D.
type shapeSlice = []component.ColliderShape

// shadowState is a deep snapshot of the ECS physics components last applied to Box2D for one
// entity. Components are mutated in place through their handles, so Shapes and each shape's
// ChainPoints are cloned on capture: the shadow never shares a backing array with live ECS storage,
// and an in-place edit is detected on the next reconcile.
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
	pb.Shapes = cloneShapes(pb.Shapes)

	return shadowState{
		transform:   t,
		velocity:    v,
		physicsBody: pb,
	}
}

// cloneShapes deep-copies shapes, including each shape's ChainPoints.
func cloneShapes(shapes shapeSlice) shapeSlice {
	if len(shapes) == 0 {
		return nil
	}

	cloned := make(shapeSlice, len(shapes))
	for i := range shapes {
		cloned[i] = shapes[i]
		if len(shapes[i].ChainPoints) > 0 {
			cloned[i].ChainPoints = slices.Clone(shapes[i].ChainPoints)
		}
	}

	return cloned
}

func (s shadowState) transformDiffer(t component.Transform2D) bool {
	return s.transform != t
}

func (s shadowState) velocityDiffer(v component.Velocity2D) bool {
	return s.velocity != v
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

// classifyShapeDiff classifies changes between prev and live in a single pass. It runs for every
// body every tick, so it compares shapes in place: a ColliderShape is over 200 bytes, and passing
// each one by value would copy both sides per shape per tick. A structural mismatch returns at
// once; a mutable-only mismatch is remembered until every shape has been checked.
func classifyShapeDiff(prev, live shapeSlice) shapeDiff {
	if len(prev) != len(live) {
		return shapesStructural
	}

	diff := shapesUnchanged

	for i := range live {
		if !colliderShapeStructuralEqual(&prev[i], &live[i]) {
			return shapesStructural
		}

		if diff == shapesUnchanged && !colliderShapeMutableFieldsEqual(&prev[i], &live[i]) {
			diff = shapesMutableOnly
		}
	}

	return diff
}

// colliderShapeStructuralEqual reports whether two shapes match on every field that requires
// recreating the Box2D fixture: shape type, IsSensor (immutable in Box2D v3), local transform,
// and geometry.
func colliderShapeStructuralEqual(a, b *component.ColliderShape) bool {
	return a.ShapeType == b.ShapeType &&
		a.IsSensor == b.IsSensor &&
		a.LocalOffset == b.LocalOffset &&
		a.LocalRotation == b.LocalRotation &&
		a.Radius == b.Radius &&
		a.HalfExtents == b.HalfExtents &&
		a.CapsuleCenter1 == b.CapsuleCenter1 &&
		a.CapsuleCenter2 == b.CapsuleCenter2 &&
		polygonVerticesEqual(a, b) &&
		slices.Equal(a.ChainPoints, b.ChainPoints) &&
		a.EdgeVertices == b.EdgeVertices
}

// colliderShapeMutableFieldsEqual compares per-shape fields that Box2D can update in place
// without recreating the fixture: friction, restitution, density, and filter bits.
func colliderShapeMutableFieldsEqual(a, b *component.ColliderShape) bool {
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
func polygonVerticesEqual(a, b *component.ColliderShape) bool {
	if a.VertexCount != b.VertexCount {
		return false
	}

	for i := range min(a.VertexCount, component.MaxPolygonVertices) {
		if a.Vertices[i] != b.Vertices[i] {
			return false
		}
	}

	return true
}
