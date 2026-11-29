package component

import (
	"errors"
	"fmt"

	"github.com/argus-labs/world-engine/pkg/immutable"
	"github.com/goccy/go-json"
)

// BodyType selects how the rigid body participates in the simulation.
type BodyType uint8

const (
	// BodyTypeStatic is immovable world geometry; zero velocity; does not respond to forces.
	BodyTypeStatic BodyType = iota + 1
	// BodyTypeDynamic is fully simulated: forces, collisions, and integration apply.
	BodyTypeDynamic
	// BodyTypeKinematic is moved by setting velocity from gameplay; Box2D integrates velocity
	// into position each step. Does not respond to forces but can push dynamic bodies on
	// contact. Post-step writeback keeps ECS in sync with Box2D's integrated position.
	BodyTypeKinematic
	// BodyTypeManual is for gameplay-driven entities that use Box2D only for contact detection.
	// Under the hood it creates a kinematic body, but post-step writeback is skipped: ECS owns
	// position and velocity, and the reconciler pushes ECS values into Box2D each tick.
	// Use this for characters, enemies, and other entities where gameplay code (input handling,
	// AI, pathfinding) computes position directly.
	//
	// Box2D collision rules apply: manual bodies generate contacts with dynamic bodies only,
	// not with static or other kinematic/manual bodies.
	BodyTypeManual
)

// PhysicsBody2D holds simulation parameters for a rigid body and its collider shapes.
//
// BodyType selects static vs dynamic vs kinematic behavior. LinearDamping and AngularDamping
// are finite, non-negative simulation damping coefficients. GravityScale multiplies the
// world's gravity vector for this body; world gravity itself is runtime configuration,
// not a component field.
//
// # Body flags
//
// Active controls whether the body participates in the simulation at all. An inactive body
// has no contacts, no collisions, and is effectively removed from Box2D without destroying it.
// Set Active=false to temporarily disable an entity's physics (e.g. a dormant trap). While
// inactive the body's Velocity2D is not overwritten by post-step writeback, so an authored or
// held velocity survives the disable and is re-applied when the body is re-enabled.
//
// Awake controls whether the body is currently awake in the simulation. Setting Awake=true
// wakes a sleeping body; Box2D may put it back to sleep on subsequent ticks if nothing
// disturbs it and SleepingAllowed is true. The plugin mirrors solver sleep state back into
// this field after each step, and wakes the body when you change another param without
// touching Awake. A rebuild (snapshot restore, Plugin.Reset) wakes bodies that had active
// contacts; others keep their Awake value.
//
// SleepingAllowed controls whether Box2D is permitted to put the body to sleep when it comes
// to rest. When false, the body stays awake indefinitely.
//
// Note: Box2D v3 processes sensors in a separate overlap pass that runs regardless of body
// sleep state (only disabled bodies are skipped). Sensor contacts are not affected by sleeping.
//
// Bullet enables continuous collision detection (CCD) for fast-moving dynamic bodies to
// prevent tunneling through thin geometry. Has a performance cost; only enable for
// projectiles or similarly fast objects.
//
// FixedRotation prevents the body from rotating in response to torques or collisions.
// Useful for top-down characters that should not spin.
//
// # Shapes
//
// Shapes holds the compound collider description. Cardinal allows one instance per component
// type per entity, so compound colliders are modeled as multiple ColliderShape entries.
// Shape identity (v1): index i in Shapes identifies fixture slot i.
//
// # Defaults
//
// Box2D defaults Active, Awake, and SleepingAllowed to true and GravityScale to 1. Use
// [NewPhysicsBody2D] to create a PhysicsBody2D with these defaults set correctly. Bare struct
// literals leave bool fields at false and GravityScale at 0, which produces an inactive,
// sleeping body with no gravity — almost never what you want.
//
// When deserializing from JSON, missing fields are defaulted to their Box2D values automatically
// via a custom UnmarshalJSON. Explicitly serialized false values are preserved exactly. Snapshots
// encode component payloads as MessagePack rather than JSON: JSON is for hand-written
// payloads and for logging, not for round-tripping a body the world is holding. (A Slice field such
// as Shapes or ColliderShape.ChainPoints encodes as a plain JSON array — see immutable.Slice.)
//
// Bullet and FixedRotation default to false (off), matching Box2D defaults.
//
// # Post-step writeback
//
// Writeback applies to dynamic and kinematic bodies: position, rotation, and Awake. Velocity
// is written back only while the body is active; a disabled body's engine velocity reads zero
// as a disablement artifact, so it is not mirrored, and the reconciler re-applies the surviving
// Velocity2D on re-enable. Static and manual bodies are not written back.
type PhysicsBody2D struct {
	BodyType        BodyType `json:"body_type"`
	LinearDamping   float64  `json:"linear_damping"`
	AngularDamping  float64  `json:"angular_damping"`
	GravityScale    float64  `json:"gravity_scale"`
	Active          bool     `json:"active"`
	Awake           bool     `json:"awake"`
	SleepingAllowed bool     `json:"sleeping_allowed"`
	Bullet          bool     `json:"bullet"`
	FixedRotation   bool     `json:"fixed_rotation"`

	Shapes immutable.Slice[ColliderShape] `json:"shapes"`
}

// NewPhysicsBody2D returns a PhysicsBody2D with the given body type, Box2D-compatible defaults
// (Active=true, Awake=true, SleepingAllowed=true, GravityScale=1), and the provided shapes.
func NewPhysicsBody2D(bodyType BodyType, shapes ...ColliderShape) PhysicsBody2D {
	return PhysicsBody2D{
		BodyType:        bodyType,
		GravityScale:    1,
		Active:          true,
		Awake:           true,
		SleepingAllowed: true,
		Shapes:          immutable.SliceOf(shapes...),
	}
}

// UnmarshalJSON decodes a PhysicsBody2D from JSON, applying Box2D-compatible defaults for
// fields missing from the payload. This handles old snapshots that predate the body flags
// (Active, Awake, SleepingAllowed default to true; GravityScale defaults to 1) while
// preserving explicitly serialized values including false.
func (p *PhysicsBody2D) UnmarshalJSON(data []byte) error {
	type raw struct {
		BodyType        BodyType        `json:"body_type"`
		LinearDamping   float64         `json:"linear_damping"`
		AngularDamping  float64         `json:"angular_damping"`
		GravityScale    *float64        `json:"gravity_scale"`
		Active          *bool           `json:"active"`
		Awake           *bool           `json:"awake"`
		SleepingAllowed *bool           `json:"sleeping_allowed"`
		Bullet          bool            `json:"bullet"`
		FixedRotation   bool            `json:"fixed_rotation"`
		Shapes          []ColliderShape `json:"shapes"`
	}

	var aux raw
	if err := json.Unmarshal(data, &aux); err != nil {
		return err
	}

	*p = PhysicsBody2D{
		BodyType:        aux.BodyType,
		LinearDamping:   aux.LinearDamping,
		AngularDamping:  aux.AngularDamping,
		GravityScale:    1,
		Active:          true,
		Awake:           true,
		SleepingAllowed: true,
		Bullet:          aux.Bullet,
		FixedRotation:   aux.FixedRotation,
		Shapes:          immutable.SliceOf(aux.Shapes...),
	}
	if aux.GravityScale != nil {
		p.GravityScale = *aux.GravityScale
	}

	if aux.Active != nil {
		p.Active = *aux.Active
	}

	if aux.Awake != nil {
		p.Awake = *aux.Awake
	}

	if aux.SleepingAllowed != nil {
		p.SleepingAllowed = *aux.SleepingAllowed
	}

	return nil
}

// Name returns the ECS component name.
func (PhysicsBody2D) Name() string { return "physics_body_2d" }

// Validate checks finite float fields, non-negative damping, a valid body type, and valid shapes.
func (p PhysicsBody2D) Validate() error {
	switch p.BodyType {
	case BodyTypeStatic, BodyTypeDynamic, BodyTypeKinematic, BodyTypeManual:
	default:
		return fmt.Errorf("physics_body_2d.body_type: invalid value %d", p.BodyType)
	}

	if !isFinite(p.LinearDamping) || p.LinearDamping < 0 {
		return fmt.Errorf("physics_body_2d.linear_damping: must be finite and non-negative, got %v", p.LinearDamping)
	}

	if !isFinite(p.AngularDamping) || p.AngularDamping < 0 {
		return fmt.Errorf("physics_body_2d.angular_damping: must be finite and non-negative, got %v", p.AngularDamping)
	}

	if !isFinite(p.GravityScale) {
		return fmt.Errorf("physics_body_2d.gravity_scale: must be finite, got %v", p.GravityScale)
	}

	if p.Shapes.Len() == 0 {
		return errors.New("physics_body_2d.shapes: at least one ColliderShape is required")
	}

	for i, shape := range p.Shapes.All() {
		if err := shape.Validate(); err != nil {
			return fmt.Errorf("physics_body_2d.shapes[%d]: %w", i, err)
		}
	}

	return nil
}
