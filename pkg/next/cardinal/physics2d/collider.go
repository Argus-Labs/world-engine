package physics2d

import (
	"errors"
	"fmt"

	"github.com/argus-labs/world-engine/pkg/box2d"
	"github.com/argus-labs/world-engine/pkg/next/cardinal"
)

// MaxPolygonVertices is the most vertices a ShapeTypeConvexPolygon collider can hold: the bound
// Box2D compiles in.
const MaxPolygonVertices = box2d.MaxPolygonVertices

// The limits Validate holds every body to. Inside them Box2D's arithmetic stays finite and its
// own preconditions hold, which is what lets the step promise never to panic on component data.
// They assume Box2D's default length unit of one metre.
const (
	// MaxCoordinate bounds the position of a body, in metres from the origin on each axis. A body
	// the simulation carries past it stops being simulated: see the package comment.
	MaxCoordinate = 50_000.0
	// MaxExtent bounds every coordinate and size of a shape, in the body's frame. With
	// MaxCoordinate it keeps every shape inside the range Box2D's broad phase accepts.
	MaxExtent = 10_000.0
	// MinExtent is the least radius of a circle or capsule and the least half-extent of a box:
	// Box2D's collision tolerance. Box2D cannot resolve a shape smaller than it, and builds no
	// capsule or edge shorter than it.
	MinExtent = 0.005
	// MaxFriction bounds the friction coefficient of a shape.
	MaxFriction = 1_000.0
	// MaxRestitution bounds the restitution coefficient of a shape.
	MaxRestitution = 1_000.0
	// MinDensity is the least density that is not zero. Zero is allowed: the shape then adds no
	// mass.
	MinDensity = 1e-6
	// MaxDensity bounds the density of a shape.
	MaxDensity = 1e6
	// MaxSpeed bounds each component of a linear velocity, in metres per second, and an angular
	// velocity, in radians per second.
	MaxSpeed = 1e6
	// MaxGravityScale bounds the size of a body's gravity scale.
	MaxGravityScale = 1e6
)

// minChainPoints is the fewest points Box2D builds a chain from.
const minChainPoints = 4

// ShapeType selects which geometry fields of a ColliderShape are used.
type ShapeType uint8

const (
	// ShapeTypeCircle uses Radius, centred on LocalOffset.
	ShapeTypeCircle ShapeType = iota + 1
	// ShapeTypeBox uses HalfExtents: a box of that half-width and half-height.
	ShapeTypeBox
	// ShapeTypeConvexPolygon uses the first VertexCount entries of Vertices.
	ShapeTypeConvexPolygon
	// ShapeTypeStaticChain uses ChainPoints as an open chain of one-sided segments. It has no
	// mass: it is meant for static, kinematic and manual bodies, and a dynamic body made only of
	// chains and edges has no mass and is not pushed by anything.
	ShapeTypeStaticChain
	// ShapeTypeStaticChainLoop is ShapeTypeStaticChain with the last point joined to the first.
	ShapeTypeStaticChainLoop
	// ShapeTypeEdge uses EdgeVertices: one two-sided segment. It has no mass either.
	ShapeTypeEdge
	// ShapeTypeCapsule uses CapsuleCenter1, CapsuleCenter2 and Radius.
	ShapeTypeCapsule
)

// ShapeFilter is the collision filter of one shape. Two shapes collide when each one's
// CategoryBits meets the other's MaskBits, unless they share a non-zero GroupIndex: a positive
// shared group always collides and a negative one never does.
type ShapeFilter struct {
	CategoryBits uint64
	MaskBits     uint64
	GroupIndex   int32
}

// ColliderShape is one shape of a body. Its geometry is given in the shape's own frame, which
// LocalOffset and LocalRotation place on the body; only the fields its ShapeType names are used.
//
// A shape with CategoryBits or MaskBits zero collides with nothing: set both.
type ColliderShape struct {
	ShapeType     ShapeType
	LocalOffset   Vec2
	LocalRotation float64
	// IsSensor makes the shape report overlaps as triggers and collide with nothing.
	IsSensor bool

	Radius         float64
	HalfExtents    Vec2
	Vertices       [MaxPolygonVertices]Vec2
	VertexCount    int
	ChainPoints    cardinal.List[Vec2]
	EdgeVertices   [2]Vec2
	CapsuleCenter1 Vec2
	CapsuleCenter2 Vec2

	Friction     float64
	Restitution  float64
	Density      float64
	CategoryBits uint64
	MaskBits     uint64
	GroupIndex   int32
}

// WithVertices returns a copy of s with vertices as its polygon geometry and VertexCount set to
// match. Slots past the count are zeroed. More than MaxPolygonVertices vertices are not kept, and
// Validate then reports the count.
func (s ColliderShape) WithVertices(vertices ...Vec2) ColliderShape {
	s.Vertices = [MaxPolygonVertices]Vec2{}
	copy(s.Vertices[:], vertices)
	s.VertexCount = len(vertices)

	return s
}

// PolygonVertices returns the live polygon vertices, Vertices[:VertexCount], or nil when
// VertexCount is out of range.
func (s ColliderShape) PolygonVertices() []Vec2 {
	if s.VertexCount < 0 || s.VertexCount > MaxPolygonVertices {
		return nil
	}

	return s.Vertices[:s.VertexCount]
}

// Filter returns the shape's collision filter.
func (s ColliderShape) Filter() ShapeFilter {
	return ShapeFilter{CategoryBits: s.CategoryBits, MaskBits: s.MaskBits, GroupIndex: s.GroupIndex}
}

// Validate checks everything Box2D needs to build the shape: finite numbers within MaxExtent, a
// material within its bounds, and geometry of the shape's type that Box2D can build. A shape that
// fails is never handed to Box2D.
func (s ColliderShape) Validate() error {
	if err := s.validateScalars(); err != nil {
		return err
	}

	if err := s.validatePoints(); err != nil {
		return err
	}

	return s.validateGeometry()
}

// within reports whether lo <= f <= hi. It is false for a number that is not finite.
func within(f, lo, hi float64) bool { return f >= lo && f <= hi }

func (s ColliderShape) validateScalars() error {
	if !isFinite(s.LocalRotation) {
		return errors.New("local_rotation: must be finite")
	}

	if !within(s.Friction, 0, MaxFriction) {
		return fmt.Errorf("friction: must be between 0 and %v, got %v", MaxFriction, s.Friction)
	}

	if !within(s.Restitution, 0, MaxRestitution) {
		return fmt.Errorf("restitution: must be between 0 and %v, got %v", MaxRestitution, s.Restitution)
	}

	if s.Density != 0 && !within(s.Density, MinDensity, MaxDensity) {
		return fmt.Errorf("density: must be 0 or between %v and %v, got %v", MinDensity, MaxDensity, s.Density)
	}

	if !within(s.Radius, 0, MaxExtent) {
		return fmt.Errorf("radius: must be between 0 and %v, got %v", MaxExtent, s.Radius)
	}

	return nil
}

// validatePoints checks every point a shape can carry, whatever its type: every slot is state,
// so a number that is not finite must not sit in an unused one either.
func (s ColliderShape) validatePoints() error {
	if err := validateVec2("local_offset", s.LocalOffset, MaxExtent); err != nil {
		return err
	}

	if err := validateVec2("half_extents", s.HalfExtents, MaxExtent); err != nil {
		return err
	}

	if err := validateVec2("capsule_center1", s.CapsuleCenter1, MaxExtent); err != nil {
		return err
	}

	if err := validateVec2("capsule_center2", s.CapsuleCenter2, MaxExtent); err != nil {
		return err
	}

	if s.VertexCount < 0 || s.VertexCount > MaxPolygonVertices {
		return fmt.Errorf("vertex_count: must be between 0 and %d, got %d", MaxPolygonVertices, s.VertexCount)
	}

	for i, v := range s.Vertices {
		if !inRange(v, MaxExtent) {
			return validateVec2(fmt.Sprintf("vertices[%d]", i), v, MaxExtent)
		}
	}

	for i, v := range s.ChainPoints.All() {
		if !inRange(v, MaxExtent) {
			return validateVec2(fmt.Sprintf("chain_points[%d]", i), v, MaxExtent)
		}
	}

	for i, v := range s.EdgeVertices {
		if !inRange(v, MaxExtent) {
			return validateVec2(fmt.Sprintf("edge_vertices[%d]", i), v, MaxExtent)
		}
	}

	return nil
}

// inRange reports whether validateVec2 passes v. The loops above ask it first, so that the name
// of a field is put together only for the one that fails: this runs for every shape of every body
// the game edits.
func inRange(v Vec2, limit float64) bool {
	return within(v.X, -limit, limit) && within(v.Y, -limit, limit)
}

// validateGeometry checks that the fields the shape's type uses describe a shape Box2D can
// build. Box2D only asserts these, and asserts are compiled out: a box of no size becomes a body
// whose mass is not a number, and a capsule or an edge shorter than Box2D's tolerance is not
// built at all.
func (s ColliderShape) validateGeometry() error {
	switch s.ShapeType {
	case ShapeTypeCircle:
		if s.Radius < MinExtent {
			return fmt.Errorf("radius: must be at least %v, got %v", MinExtent, s.Radius)
		}
	case ShapeTypeCapsule:
		if s.Radius < MinExtent {
			return fmt.Errorf("radius: must be at least %v, got %v", MinExtent, s.Radius)
		}

		if c := capsuleOf(&s); !longEnough(c.Center1, c.Center2) {
			return fmt.Errorf("capsule_center2: must be more than %v from capsule_center1 (use a circle)", MinExtent)
		}
	case ShapeTypeBox:
		if !within(s.HalfExtents.X, MinExtent, MaxExtent) || !within(s.HalfExtents.Y, MinExtent, MaxExtent) {
			return fmt.Errorf("half_extents: must be at least %v, got (%v, %v)",
				MinExtent, s.HalfExtents.X, s.HalfExtents.Y)
		}
	case ShapeTypeConvexPolygon:
		if s.VertexCount < 3 {
			return fmt.Errorf("vertex_count: a convex polygon needs at least 3 vertices, got %d", s.VertexCount)
		}

		if hull := polygonHull(s); hull.Count < 3 {
			return errors.New("vertices: the points do not span a convex polygon")
		}
	case ShapeTypeStaticChain, ShapeTypeStaticChainLoop:
		if s.ChainPoints.Len() < minChainPoints {
			return fmt.Errorf("chain_points: a chain needs at least %d points, got %d",
				minChainPoints, s.ChainPoints.Len())
		}
	case ShapeTypeEdge:
		if seg := segmentOf(&s); !longEnough(seg.Point1, seg.Point2) {
			return fmt.Errorf("edge_vertices: the two points must be more than %v apart", MinExtent)
		}
	default:
		return fmt.Errorf("shape_type: unknown value %d", s.ShapeType)
	}

	return nil
}

// longEnough is the test Box2D applies, to the points it is given, before it builds a capsule or
// a segment: it builds neither from two points within its tolerance of each other.
func longEnough(a, b box2d.Vec2) bool {
	return box2d.DistanceSquared(a, b) > box2d.LinearSlop*box2d.LinearSlop
}
