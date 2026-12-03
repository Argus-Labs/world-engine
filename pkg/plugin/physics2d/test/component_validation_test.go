package physics2d_test

import (
	"encoding/json"
	"math"
	"testing"

	physics "github.com/argus-labs/world-engine/pkg/plugin/physics2d"
	phycomp "github.com/argus-labs/world-engine/pkg/plugin/physics2d/component"
	"github.com/stretchr/testify/require"
)

func TestValidate_Transform2D(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name    string
		in      phycomp.Transform2D
		wantErr string
	}{
		{"valid", phycomp.Transform2D{Position: phycomp.Vec2{X: 1, Y: -2.5}, Rotation: 3.14}, ""},
		{"zero", phycomp.Transform2D{}, ""},
		{"nan_position", phycomp.Transform2D{Position: phycomp.Vec2{X: math.NaN()}}, "position"},
		{"inf_position", phycomp.Transform2D{Position: phycomp.Vec2{Y: math.Inf(1)}}, "position"},
		{"nan_rotation", phycomp.Transform2D{Rotation: math.NaN()}, "rotation"},
		{"inf_rotation", phycomp.Transform2D{Rotation: math.Inf(-1)}, "rotation"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			err := tc.in.Validate()
			if tc.wantErr == "" {
				require.NoError(t, err)
				return
			}

			require.ErrorContains(t, err, tc.wantErr)
		})
	}
}

func TestValidate_Velocity2D(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name    string
		in      phycomp.Velocity2D
		wantErr string
	}{
		{"valid", phycomp.Velocity2D{Linear: phycomp.Vec2{X: 5, Y: -3}, Angular: 1.5}, ""},
		{"zero", phycomp.Velocity2D{}, ""},
		{"nan_linear", phycomp.Velocity2D{Linear: phycomp.Vec2{X: math.NaN()}}, "linear"},
		{"inf_angular", phycomp.Velocity2D{Angular: math.Inf(1)}, "angular"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			err := tc.in.Validate()
			if tc.wantErr == "" {
				require.NoError(t, err)
				return
			}

			require.ErrorContains(t, err, tc.wantErr)
		})
	}
}

func TestValidate_ColliderShape(t *testing.T) {
	t.Parallel()

	validCircle := phycomp.ColliderShape{
		ShapeType: phycomp.ShapeTypeCircle, Radius: 0.5, Density: 1, Friction: 0.3,
		CategoryBits: 0xFFFF, MaskBits: 0xFFFF,
	}

	pastBound := phycomp.ColliderShape{ShapeType: phycomp.ShapeTypeConvexPolygon}.WithVertices(
		phycomp.Vec2{X: 0, Y: 0}, phycomp.Vec2{X: 1, Y: 0}, phycomp.Vec2{X: 0.5, Y: 1},
	)
	pastBound.VertexCount = phycomp.MaxPolygonVertices + 1

	cases := []struct {
		name    string
		in      phycomp.ColliderShape
		wantErr string
	}{
		{"valid_circle", validCircle, ""},
		{"valid_box", phycomp.ColliderShape{
			ShapeType: phycomp.ShapeTypeBox, HalfExtents: phycomp.Vec2{X: 1, Y: 0.5},
			Density: 1, CategoryBits: 0xFFFF, MaskBits: 0xFFFF,
		}, ""},
		{"valid_polygon", phycomp.ColliderShape{
			ShapeType: phycomp.ShapeTypeConvexPolygon, CategoryBits: 0xFFFF, MaskBits: 0xFFFF,
		}.WithVertices(
			phycomp.Vec2{X: 0, Y: 0}, phycomp.Vec2{X: 1, Y: 0}, phycomp.Vec2{X: 0.5, Y: 1},
		), ""},
		{"valid_chain", phycomp.ColliderShape{
			ShapeType:    phycomp.ShapeTypeStaticChain,
			ChainPoints:  []phycomp.Vec2{{X: 0, Y: 0}, {X: 5, Y: 1}},
			CategoryBits: 0xFFFF, MaskBits: 0xFFFF,
		}, ""},
		{"valid_chain_loop", phycomp.ColliderShape{
			ShapeType: phycomp.ShapeTypeStaticChainLoop,
			ChainPoints: []phycomp.Vec2{
				{X: 0, Y: 0}, {X: 5, Y: 0},
				{X: 5, Y: 5}, {X: 0, Y: 5},
			},
			CategoryBits: 0xFFFF, MaskBits: 0xFFFF,
		}, ""},
		{"valid_edge", phycomp.ColliderShape{
			ShapeType: phycomp.ShapeTypeEdge, EdgeVertices: [2]phycomp.Vec2{{X: 0, Y: 0}, {X: 3, Y: 0}},
			CategoryBits: 0xFFFF, MaskBits: 0xFFFF,
		}, ""},
		{"unused_geometry_ignored", phycomp.ColliderShape{
			ShapeType: phycomp.ShapeTypeCircle, Radius: 1, HalfExtents: phycomp.Vec2{X: 5, Y: 5},
		}, ""},
		{"zero_shape_type", phycomp.ColliderShape{}, "shape_type"},
		{"invalid_shape_type", phycomp.ColliderShape{ShapeType: 99}, "shape_type"},
		{"nan_radius", phycomp.ColliderShape{ShapeType: phycomp.ShapeTypeCircle, Radius: math.NaN()}, "radius"},
		{"nan_friction", phycomp.ColliderShape{ShapeType: phycomp.ShapeTypeCircle, Friction: math.NaN()}, "friction"},
		{"inf_restitution", phycomp.ColliderShape{
			ShapeType: phycomp.ShapeTypeCircle, Restitution: math.Inf(1),
		}, "restitution"},
		{"inf_density", phycomp.ColliderShape{ShapeType: phycomp.ShapeTypeCircle, Density: math.Inf(-1)}, "density"},
		{"nan_local_offset", phycomp.ColliderShape{
			ShapeType: phycomp.ShapeTypeCircle, LocalOffset: phycomp.Vec2{X: math.NaN()},
		}, "local_offset"},
		{"inf_local_rotation", phycomp.ColliderShape{
			ShapeType: phycomp.ShapeTypeCircle, LocalRotation: math.Inf(1),
		}, "local_rotation"},
		{"vertex_count_past_bound", pastBound, "vertex_count"},
		{"negative_vertex_count", phycomp.ColliderShape{
			ShapeType: phycomp.ShapeTypeConvexPolygon, VertexCount: -1,
		}, "vertex_count"},
		{"nan_vertex", phycomp.ColliderShape{ShapeType: phycomp.ShapeTypeConvexPolygon}.WithVertices(
			phycomp.Vec2{X: 0, Y: 0}, phycomp.Vec2{X: math.NaN(), Y: 0}, phycomp.Vec2{X: 0, Y: 1},
		), "vertices[1]"},
		{"inf_chain_point", phycomp.ColliderShape{
			ShapeType:   phycomp.ShapeTypeStaticChain,
			ChainPoints: []phycomp.Vec2{{X: 0, Y: 0}, {X: 0, Y: math.Inf(1)}},
		}, "chain_points[1]"},
		{"nan_edge_vertex", phycomp.ColliderShape{
			ShapeType:    phycomp.ShapeTypeEdge,
			EdgeVertices: [2]phycomp.Vec2{{X: math.NaN(), Y: 0}, {X: 1, Y: 0}},
		}, "edge_vertices[0]"},
		{"inf_half_extents", phycomp.ColliderShape{
			ShapeType: phycomp.ShapeTypeBox, HalfExtents: phycomp.Vec2{X: math.Inf(1), Y: 1},
		}, "half_extents"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			err := tc.in.Validate()
			if tc.wantErr == "" {
				require.NoError(t, err)
				return
			}

			require.ErrorContains(t, err, tc.wantErr)
		})
	}

	require.Nil(t, pastBound.PolygonVertices(), "an out-of-range count yields no vertices to hand Box2D")
}

// An over-long vertex list is a bad asset, not a bug, so it has to reach Validate rather than end
// the tick. WithVertices records the count it was asked for; the array holds fewer, and that
// mismatch is what Validate reports.
func TestWithVertices_ReportsPastBoundInsteadOfPanicking(t *testing.T) {
	t.Parallel()

	tooMany := make([]phycomp.Vec2, phycomp.MaxPolygonVertices+1)

	var shape phycomp.ColliderShape

	require.NotPanics(t, func() {
		shape = phycomp.ColliderShape{ShapeType: phycomp.ShapeTypeConvexPolygon}.WithVertices(tooMany...)
	}, "a bad polygon must not take the shard down with it")

	require.Equal(t, phycomp.MaxPolygonVertices+1, shape.VertexCount)
	require.ErrorContains(t, shape.Validate(), "vertex_count")
	require.Nil(t, shape.PolygonVertices(), "no vertices are handed to Box2D")
}

func TestWithVertices_ZeroesTheUnusedTail(t *testing.T) {
	t.Parallel()

	four := phycomp.ColliderShape{ShapeType: phycomp.ShapeTypeConvexPolygon}.WithVertices(
		phycomp.Vec2{X: -1, Y: -1}, phycomp.Vec2{X: 1, Y: -1},
		phycomp.Vec2{X: 1, Y: 1}, phycomp.Vec2{X: -1, Y: 1},
	)
	three := four.WithVertices(
		phycomp.Vec2{X: -1, Y: -1}, phycomp.Vec2{X: 1, Y: -1}, phycomp.Vec2{X: 0, Y: 1},
	)
	require.Equal(t, 3, three.VertexCount)
	require.Len(t, three.PolygonVertices(), 3)
	require.Equal(t, phycomp.Vec2{}, three.Vertices[3], "the fourth vertex must not survive the narrowing")
}

func TestValidate_PhysicsBody2D(t *testing.T) {
	t.Parallel()

	validBody := func(mod func(*phycomp.PhysicsBody2D)) phycomp.PhysicsBody2D {
		pb := physics.NewPhysicsBody2D(phycomp.BodyTypeDynamic, circleColliderShapes()...)
		if mod != nil {
			mod(&pb)
		}

		return pb
	}

	cases := []struct {
		name     string
		in       phycomp.PhysicsBody2D
		wantErrs []string
	}{
		{"valid_dynamic", validBody(nil), nil},
		{"zero_damping", validBody(func(p *phycomp.PhysicsBody2D) { p.LinearDamping = 0; p.AngularDamping = 0 }), nil},
		{"no_shapes", phycomp.PhysicsBody2D{BodyType: phycomp.BodyTypeDynamic}, []string{"shapes"}},
		{"zero_body_type", phycomp.PhysicsBody2D{Shapes: circleColliderShapes()}, []string{"body_type"}},
		{"invalid_body_type", phycomp.PhysicsBody2D{
			BodyType: 99, Shapes: circleColliderShapes(),
		}, []string{"body_type"}},
		{"nan_linear_damping", validBody(func(p *phycomp.PhysicsBody2D) { p.LinearDamping = math.NaN() }),
			[]string{"linear_damping"}},
		{"inf_angular_damping", validBody(func(p *phycomp.PhysicsBody2D) { p.AngularDamping = math.Inf(1) }),
			[]string{"angular_damping"}},
		{"neg_linear_damping", validBody(func(p *phycomp.PhysicsBody2D) { p.LinearDamping = -0.1 }),
			[]string{"linear_damping", "non-negative"}},
		{"neg_angular_damping", validBody(func(p *phycomp.PhysicsBody2D) { p.AngularDamping = -1e-9 }),
			[]string{"angular_damping", "non-negative"}},
		{"inf_gravity_scale", validBody(func(p *phycomp.PhysicsBody2D) { p.GravityScale = math.Inf(-1) }),
			[]string{"gravity_scale"}},
		{"nan_gravity_scale", validBody(func(p *phycomp.PhysicsBody2D) { p.GravityScale = math.NaN() }),
			[]string{"gravity_scale"}},
		{"invalid_shape", physics.NewPhysicsBody2D(phycomp.BodyTypeDynamic, phycomp.ColliderShape{ShapeType: 99}),
			[]string{"shapes[0]"}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			err := tc.in.Validate()
			if len(tc.wantErrs) == 0 {
				require.NoError(t, err)
				return
			}

			for _, sub := range tc.wantErrs {
				require.ErrorContains(t, err, sub)
			}
		})
	}

	for _, bt := range []phycomp.BodyType{
		phycomp.BodyTypeStatic,
		phycomp.BodyTypeDynamic,
		phycomp.BodyTypeKinematic,
		phycomp.BodyTypeManual,
	} {
		require.NoError(t, physics.NewPhysicsBody2D(bt, circleColliderShapes()...).Validate(), "body type %d", bt)
	}
}

func TestNewPhysicsBody2D_Defaults(t *testing.T) {
	t.Parallel()

	pb := physics.NewPhysicsBody2D(physics.BodyTypeDynamic, circleColliderShapes()...)
	require.Equal(t, physics.BodyTypeDynamic, pb.BodyType)
	require.InDelta(t, 1.0, pb.GravityScale, 1e-12)
	require.True(t, pb.Active)
	require.True(t, pb.Awake)
	require.True(t, pb.SleepingAllowed)
	require.False(t, pb.Bullet)
	require.False(t, pb.FixedRotation)
	require.InDelta(t, 0.0, pb.LinearDamping, 1e-12)
	require.InDelta(t, 0.0, pb.AngularDamping, 1e-12)
	require.Len(t, pb.Shapes, 1)

	multi := physics.NewPhysicsBody2D(physics.BodyTypeStatic, circleColliderShapes()[0], boxColliderShapes(1, 1)[0])
	require.Len(t, multi.Shapes, 2)

	for _, kind := range []physics.BodyType{
		physics.BodyTypeStatic, physics.BodyTypeDynamic, physics.BodyTypeKinematic, physics.BodyTypeManual,
	} {
		require.Equal(t, kind, physics.NewPhysicsBody2D(kind, circleColliderShapes()...).BodyType)
	}
}

func TestUnmarshalPhysicsBody2D_MissingFieldsGetDefaults(t *testing.T) {
	t.Parallel()

	data := `{
		"body_type": 2,
		"shapes": [{"shape_type": 1, "radius": 0.5, "category_bits": 65535, "mask_bits": 65535}]
	}`

	var pb phycomp.PhysicsBody2D
	require.NoError(t, json.Unmarshal([]byte(data), &pb))
	require.Equal(t, phycomp.BodyTypeDynamic, pb.BodyType)
	require.InDelta(t, 1.0, pb.GravityScale, 1e-12, "missing gravity_scale defaults to 1")
	require.True(t, pb.Active, "missing active defaults to true")
	require.True(t, pb.Awake, "missing awake defaults to true")
	require.True(t, pb.SleepingAllowed, "missing sleeping_allowed defaults to true")
	require.False(t, pb.Bullet)
	require.False(t, pb.FixedRotation)
}

func TestUnmarshalPhysicsBody2D_ExplicitFalsePreserved(t *testing.T) {
	t.Parallel()

	data := `{
		"body_type": 2,
		"active": false,
		"awake": false,
		"sleeping_allowed": false,
		"gravity_scale": 0,
		"shapes": [{"shape_type": 1, "radius": 0.5, "category_bits": 65535, "mask_bits": 65535}]
	}`

	var pb phycomp.PhysicsBody2D
	require.NoError(t, json.Unmarshal([]byte(data), &pb))
	require.False(t, pb.Active, "explicit false preserved")
	require.False(t, pb.Awake, "explicit false preserved")
	require.False(t, pb.SleepingAllowed, "explicit false preserved")
	require.InDelta(t, 0.0, pb.GravityScale, 1e-12, "explicit 0 preserved")
}

func TestUnmarshalPhysicsBody2D_FullPayload(t *testing.T) {
	t.Parallel()

	data := `{
		"body_type": 3,
		"linear_damping": 0.5,
		"angular_damping": 0.3,
		"gravity_scale": 2.0,
		"active": true,
		"awake": true,
		"sleeping_allowed": false,
		"bullet": true,
		"fixed_rotation": true,
		"shapes": [
			{"shape_type": 1, "radius": 1.0, "density": 2.0, "friction": 0.5, "category_bits": 1, "mask_bits": 65535}
		]
	}`

	var pb phycomp.PhysicsBody2D
	require.NoError(t, json.Unmarshal([]byte(data), &pb))
	require.Equal(t, phycomp.BodyTypeKinematic, pb.BodyType)
	require.InDelta(t, 0.5, pb.LinearDamping, 1e-12)
	require.InDelta(t, 0.3, pb.AngularDamping, 1e-12)
	require.InDelta(t, 2.0, pb.GravityScale, 1e-12)
	require.True(t, pb.Active)
	require.True(t, pb.Awake)
	require.False(t, pb.SleepingAllowed)
	require.True(t, pb.Bullet)
	require.True(t, pb.FixedRotation)
	require.Len(t, pb.Shapes, 1)
	require.InDelta(t, 2.0, pb.Shapes[0].Density, 1e-12)
}

func TestPhysicsBody2D_ChainPointsJSONRoundTrips(t *testing.T) {
	t.Parallel()

	data := `{
		"body_type": 1,
		"shapes": [{"shape_type": 4, "chain_points": [{"x":0,"y":0},{"x":1,"y":0},{"x":2,"y":1}]}]
	}`

	var pb phycomp.PhysicsBody2D
	require.NoError(t, json.Unmarshal([]byte(data), &pb))
	require.Len(t, pb.Shapes, 1)

	shape := pb.Shapes[0]
	require.Equal(t, phycomp.ShapeTypeStaticChain, shape.ShapeType)
	require.Equal(t, []phycomp.Vec2{
		{X: 0, Y: 0},
		{X: 1, Y: 0},
		{X: 2, Y: 1},
	}, shape.ChainPoints)

	out, err := json.Marshal(pb)
	require.NoError(t, err)

	var back phycomp.PhysicsBody2D
	require.NoError(t, json.Unmarshal(out, &back))
	require.Equal(t, pb, back)
}

// Event names are a wire contract: renaming one silently breaks consumers subscribing by name.
func TestEventNames(t *testing.T) {
	t.Parallel()
	require.Equal(t, "physics2d_contact_begin", physics.ContactBeginEvent{}.Name())
	require.Equal(t, "physics2d_contact_end", physics.ContactEndEvent{}.Name())
	require.Equal(t, "physics2d_trigger_begin", physics.TriggerBeginEvent{}.Name())
	require.Equal(t, "physics2d_trigger_end", physics.TriggerEndEvent{}.Name())
}

func TestComponentNames(t *testing.T) {
	t.Parallel()
	require.Equal(t, "transform_2d", phycomp.Transform2D{}.Name())
	require.Equal(t, "velocity_2d", phycomp.Velocity2D{}.Name())
	require.Equal(t, "physics_body_2d", phycomp.PhysicsBody2D{}.Name())
	require.Equal(t, "physics_singleton_tag", phycomp.PhysicsSingletonTag{}.Name())
	require.Equal(t, "active_contacts", phycomp.ActiveContacts{}.Name())
}
