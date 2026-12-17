package physics

import (
	"errors"
	"fmt"
	"math"

	"github.com/argus-labs/world-engine/world"
)

// Vec2 is a 2D vector in world space.
type Vec2 struct {
	X float64
	Y float64
}

// Transform2D is the world-space pose of an entity: the origin of its body and its rotation in
// radians, counter-clockwise with Y up.
type Transform2D struct {
	Position Vec2
	Rotation float64
}

// Validate checks that the transform is finite and its position within MaxCoordinate.
func (t Transform2D) Validate() error {
	if err := validateVec2("transform.position", t.Position, MaxCoordinate); err != nil {
		return err
	}

	if !isFinite(t.Rotation) {
		return errors.New("transform.rotation: must be finite")
	}

	return nil
}

// Velocity2D is the linear velocity of an entity in world space and its angular velocity in
// radians per second.
type Velocity2D struct {
	Linear  Vec2
	Angular float64
}

// Validate checks that the velocity is finite and within MaxSpeed.
func (v Velocity2D) Validate() error {
	if err := validateVec2("velocity.linear", v.Linear, MaxSpeed); err != nil {
		return err
	}

	if !within(v.Angular, -MaxSpeed, MaxSpeed) {
		return fmt.Errorf("velocity.angular: must be finite and within %v of zero, got %v", MaxSpeed, v.Angular)
	}

	return nil
}

// BodyType selects how a body takes part in the simulation.
type BodyType uint8

const (
	// BodyTypeStatic is immovable world geometry. Its velocity is ignored, and the step never
	// writes its components.
	BodyTypeStatic BodyType = iota + 1
	// BodyTypeDynamic is fully simulated: forces, collisions and integration apply. The step
	// writes its Transform2D, Velocity2D and the Awake flag every tick it is awake.
	BodyTypeDynamic
	// BodyTypeKinematic moves by the velocity the game sets and is not pushed by anything. The
	// step integrates the velocity and writes the new Transform2D.
	BodyTypeKinematic
	// BodyTypeManual is a body the game places itself and uses only to detect contacts: the step
	// reads its Transform2D and never writes it. It collides like a kinematic body, so it touches
	// dynamic bodies only, never static, kinematic or other manual ones.
	BodyTypeManual
)

// PhysicsBody2D holds the simulation parameters of a rigid body and its collider shapes.
// An entity is simulated while it has a Transform2D, a Velocity2D and a PhysicsBody2D that all
// pass Validate.
//
// Build one with [NewPhysicsBody2D]. A bare struct literal leaves Active, Awake and
// SleepingAllowed false and GravityScale zero: an inactive body, which is rarely what is meant.
//
// Active says whether the body takes part at all: an inactive body has no contacts and does not
// move. Awake is the solver's sleep state: the step writes it as bodies fall asleep and wake, and
// a game writes true to wake a body or false to ask for it to sleep. A body asked to sleep, or
// spawned asleep, sleeps where it is and loses its velocity. Any other change to a sleeping
// body's components wakes it. SleepingAllowed false keeps the body awake for good. Bullet turns
// on continuous collision against other dynamic bodies, at a cost. FixedRotation stops collisions
// and torques from turning the body.
//
// SleepStamp belongs to the step, which writes it with Awake: it marks the pose and parameters a
// body fell asleep with, so that a change made to a sleeping body is noticed. Leave it as it is.
// Zero, which is what NewPhysicsBody2D and a struct literal give, is right for a new body.
//
// Shape i of Shapes is collider slot i: contact signals and query hits name a shape by that index.
//
//nolint:revive // The Go type name pins physics2d.PhysicsBody2D in existing wire locks.
type PhysicsBody2D struct {
	BodyType        BodyType
	LinearDamping   float64
	AngularDamping  float64
	GravityScale    float64
	Active          bool
	Awake           bool
	SleepingAllowed bool
	Bullet          bool
	FixedRotation   bool
	SleepStamp      uint64
	Shapes          world.List[ColliderShape]
}

// NewPhysicsBody2D returns a body of the given type with the usual defaults (active, awake,
// allowed to sleep, gravity scale 1) and the given shapes.
func NewPhysicsBody2D(bodyType BodyType, shapes ...ColliderShape) PhysicsBody2D {
	return PhysicsBody2D{
		BodyType:        bodyType,
		GravityScale:    1,
		Active:          true,
		Awake:           true,
		SleepingAllowed: true,
		Shapes:          world.ListOf(shapes...),
	}
}

// Validate checks the body type, that the scalars are finite and the damping is not negative,
// and that there is at least one shape and every shape is valid.
func (p PhysicsBody2D) Validate() error {
	switch p.BodyType {
	case BodyTypeStatic, BodyTypeDynamic, BodyTypeKinematic, BodyTypeManual:
	default:
		return fmt.Errorf("body.body_type: invalid value %d", p.BodyType)
	}

	if !isFinite(p.LinearDamping) || p.LinearDamping < 0 {
		return fmt.Errorf("body.linear_damping: must be finite and not negative, got %v", p.LinearDamping)
	}

	if !isFinite(p.AngularDamping) || p.AngularDamping < 0 {
		return fmt.Errorf("body.angular_damping: must be finite and not negative, got %v", p.AngularDamping)
	}

	if !within(p.GravityScale, -MaxGravityScale, MaxGravityScale) {
		return fmt.Errorf("body.gravity_scale: must be finite and within %v of zero, got %v",
			MaxGravityScale, p.GravityScale)
	}

	if p.Shapes.Len() == 0 {
		return errors.New("body.shapes: at least one ColliderShape is required")
	}

	for i, shape := range p.Shapes.All() {
		if err := shape.Validate(); err != nil {
			return fmt.Errorf("body.shapes[%d]: %w", i, err)
		}
	}

	return nil
}

func isFinite(f float64) bool {
	return !math.IsNaN(f) && !math.IsInf(f, 0)
}

func isFiniteVec(v Vec2) bool {
	return isFinite(v.X) && isFinite(v.Y)
}

// validateVec2 checks that both components of v are finite and within limit of zero.
func validateVec2(field string, v Vec2, limit float64) error {
	if !isFinite(v.X) || !isFinite(v.Y) {
		return fmt.Errorf("%s: must be finite (got %v, %v)", field, v.X, v.Y)
	}

	if !within(v.X, -limit, limit) || !within(v.Y, -limit, limit) {
		return fmt.Errorf("%s: must be within %v of zero on each axis (got %v, %v)", field, limit, v.X, v.Y)
	}

	return nil
}
