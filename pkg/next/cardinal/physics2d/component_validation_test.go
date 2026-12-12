package physics2d_test

import (
	"fmt"
	"math"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/pkg/next/cardinal"
	physics "github.com/argus-labs/world-engine/pkg/next/cardinal/physics2d"
)

// validationEdit returns base with edit applied: an otherwise valid shape that breaks one rule.
func validationEdit(base physics.ColliderShape, edit func(s *physics.ColliderShape)) physics.ColliderShape {
	edit(&base)

	return base
}

// validationCircleShapes is the one-circle shape list the body cases share.
func validationCircleShapes() []physics.ColliderShape {
	return []physics.ColliderShape{withFilter(circle(0.5), 0xFFFF, 0xFFFF, 0)}
}

func TestValidate_Transform2D(t *testing.T) {
	t.Parallel()

	const beyond = physics.MaxCoordinate + 1

	cases := []struct {
		name    string
		in      physics.Transform2D
		wantErr string
	}{
		{"valid", physics.Transform2D{Position: vec(1, -2.5), Rotation: 3.14}, ""},
		{"zero", physics.Transform2D{}, ""},
		{"nan_position", physics.Transform2D{Position: vec(math.NaN(), 0)}, "position: must be finite"},
		{"nan_position_y", physics.Transform2D{Position: vec(0, math.NaN())}, "position: must be finite"},
		{"inf_position", physics.Transform2D{Position: vec(0, math.Inf(1))}, "position: must be finite"},
		{"neg_inf_position", physics.Transform2D{Position: vec(math.Inf(-1), 0)}, "position: must be finite"},
		{"nan_rotation", physics.Transform2D{Rotation: math.NaN()}, "rotation"},
		{"inf_rotation", physics.Transform2D{Rotation: math.Inf(-1)}, "rotation"},
		// The bound on coordinates is new: the old plugin accepted any finite position.
		{"at_max_coordinate", physics.Transform2D{
			Position: vec(physics.MaxCoordinate, -physics.MaxCoordinate),
		}, ""},
		{"beyond_max_coordinate_x", physics.Transform2D{Position: vec(beyond, 0)}, "position: must be within"},
		{"beyond_max_coordinate_neg_x", physics.Transform2D{Position: vec(-beyond, 0)}, "position: must be within"},
		{"beyond_max_coordinate_y", physics.Transform2D{Position: vec(0, beyond)}, "position: must be within"},
		{"beyond_max_coordinate_neg_y", physics.Transform2D{Position: vec(0, -beyond)}, "position: must be within"},
		{"huge_position", physics.Transform2D{Position: vec(math.MaxFloat64, 0)}, "position: must be within"},
		// A rotation is an angle: any finite one is a pose.
		{"many_turns", physics.Transform2D{Rotation: 1e6}, ""},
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
		in      physics.Velocity2D
		wantErr string
	}{
		{"valid", physics.Velocity2D{Linear: vec(5, -3), Angular: 1.5}, ""},
		{"zero", physics.Velocity2D{}, ""},
		{"nan_linear", physics.Velocity2D{Linear: vec(math.NaN(), 0)}, "linear"},
		{"nan_linear_y", physics.Velocity2D{Linear: vec(0, math.NaN())}, "linear"},
		{"inf_linear", physics.Velocity2D{Linear: vec(math.Inf(1), 0)}, "linear"},
		{"neg_inf_linear_y", physics.Velocity2D{Linear: vec(0, math.Inf(-1))}, "linear"},
		{"nan_angular", physics.Velocity2D{Angular: math.NaN()}, "angular"},
		{"inf_angular", physics.Velocity2D{Angular: math.Inf(1)}, "angular"},
		{"neg_inf_angular", physics.Velocity2D{Angular: math.Inf(-1)}, "angular"},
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

	const beyond = physics.MaxCoordinate + 1

	triangle := []physics.Vec2{vec(0, 0), vec(1, 0), vec(0.5, 1)}

	pastBound := polygon(triangle...)
	pastBound.VertexCount = physics.MaxPolygonVertices + 1

	cases := []struct {
		name    string
		in      physics.ColliderShape
		wantErr string
	}{
		{"valid_circle", circle(0.5), ""},
		{"valid_box", box(1, 0.5), ""},
		{"valid_polygon", polygon(triangle...), ""},
		// The old plugin accepted a two-point chain. Box2D builds a chain from four points up.
		{"valid_chain", chain(vec(0, 0), vec(5, 1), vec(10, 0), vec(15, 1)), ""},
		{"valid_chain_loop", chainLoop(vec(0, 0), vec(5, 0), vec(5, 5), vec(0, 5)), ""},
		{"valid_edge", edge(vec(0, 0), vec(3, 0)), ""},
		{"valid_capsule", capsule(vec(0, -0.5), vec(0, 0.5), 0.3), ""},
		{"valid_sensor_without_density", validationEdit(circle(0.5), func(s *physics.ColliderShape) {
			s.IsSensor = true
			s.Density = 0
			s.Friction = 0
		}), ""},
		{"valid_at_max_extent", validationEdit(circle(0.5), func(s *physics.ColliderShape) {
			s.LocalOffset = vec(physics.MaxExtent, -physics.MaxExtent)
		}), ""},
		{"offset_past_max_extent", validationEdit(circle(0.5), func(s *physics.ColliderShape) {
			s.LocalOffset = vec(math.Nextafter(physics.MaxExtent, math.Inf(1)), 0)
		}), "local_offset: must be within"},
		{"circle_below_min_extent", circle(math.Nextafter(physics.MinExtent, 0)), "radius: must be at least"},
		{"circle_at_min_extent", circle(physics.MinExtent), ""},
		{"box_below_min_extent", box(1, math.Nextafter(physics.MinExtent, 0)), "half_extents: must be at least"},
		{"capsule_too_short", capsule(vec(0, 0), vec(0, physics.MinExtent), 0.3), "capsule_center2: must be more than"},
		{"edge_too_short", edge(vec(0, 0), vec(physics.MinExtent, 0)), "edge_vertices: the two points must be"},
		{"friction_past_max", validationEdit(circle(0.5), func(s *physics.ColliderShape) {
			s.Friction = math.Nextafter(physics.MaxFriction, math.Inf(1))
		}), "friction: must be between 0 and"},
		{"restitution_past_max", validationEdit(circle(0.5), func(s *physics.ColliderShape) {
			s.Restitution = math.Nextafter(physics.MaxRestitution, math.Inf(1))
		}), "restitution: must be between 0 and"},
		{"density_below_min", validationEdit(circle(0.5), func(s *physics.ColliderShape) {
			s.Density = math.Nextafter(physics.MinDensity, 0)
		}), "density: must be 0 or between"},
		{"density_past_max", validationEdit(circle(0.5), func(s *physics.ColliderShape) {
			s.Density = math.Nextafter(physics.MaxDensity, math.Inf(1))
		}), "density: must be 0 or between"},
		{"density_at_bounds", validationEdit(circle(0.5), func(s *physics.ColliderShape) {
			s.Density = physics.MinDensity
			s.Friction = physics.MaxFriction
			s.Restitution = physics.MaxRestitution
		}), ""},
		{"valid_full_polygon", polygon(
			vec(2, 0), vec(1.4, 1.4), vec(0, 2), vec(-1.4, 1.4),
			vec(-2, 0), vec(-1.4, -1.4), vec(0, -2), vec(1.4, -1.4),
		), ""},

		{"invalid_shape_type", physics.ColliderShape{ShapeType: 99}, "shape_type"},
		{"zero_shape_type", physics.ColliderShape{}, "shape_type"},
		{"nan_radius", validationEdit(circle(0.5), func(s *physics.ColliderShape) { s.Radius = math.NaN() }), "radius"},
		{"nan_friction", validationEdit(circle(0.5), func(s *physics.ColliderShape) { s.Friction = math.NaN() }),
			"friction"},
		{"inf_restitution", validationEdit(circle(0.5), func(s *physics.ColliderShape) {
			s.Restitution = math.Inf(1)
		}), "restitution"},
		{"inf_density", validationEdit(circle(0.5), func(s *physics.ColliderShape) { s.Density = math.Inf(-1) }),
			"density"},
		{"nan_local_offset", validationEdit(circle(0.5), func(s *physics.ColliderShape) {
			s.LocalOffset = vec(math.NaN(), 0)
		}), "local_offset"},
		{"inf_local_rotation", validationEdit(circle(0.5), func(s *physics.ColliderShape) {
			s.LocalRotation = math.Inf(1)
		}), "local_rotation"},
		{"vertex_count_past_bound", pastBound, "vertex_count"},
		{"negative_vertex_count", validationEdit(polygon(triangle...), func(s *physics.ColliderShape) {
			s.VertexCount = -1
		}), "vertex_count"},
		{"nan_vertex", polygon(vec(0, 0), vec(math.NaN(), 0), vec(0, 1)), "vertices[1]"},
		{"inf_chain_point", chain(vec(0, 0), vec(0, math.Inf(1)), vec(1, 0), vec(2, 0)), "chain_points[1]"},
		{"nan_edge_vertex", edge(vec(math.NaN(), 0), vec(1, 0)), "edge_vertices[0]"},
		{"inf_half_extents", box(math.Inf(1), 1), "half_extents"},

		// Rules the old plugin did not have. Each case breaks one rule on an otherwise valid shape.
		{"neg_friction", validationEdit(circle(0.5), func(s *physics.ColliderShape) { s.Friction = -0.1 }),
			"friction: must be between 0 and"},
		{"neg_restitution", validationEdit(circle(0.5), func(s *physics.ColliderShape) { s.Restitution = -1e-9 }),
			"restitution: must be between 0 and"},
		{"neg_density", validationEdit(circle(0.5), func(s *physics.ColliderShape) { s.Density = -1 }),
			"density: must be 0 or between"},
		{"zero_radius_circle", circle(0), "radius: must be at least"},
		{"neg_radius_circle", circle(-1), "radius: must be between"},
		{"huge_radius_circle", circle(beyond), "radius: must be between"},
		{"zero_radius_capsule", capsule(vec(0, -0.5), vec(0, 0.5), 0), "radius: must be at least"},
		{"neg_radius_capsule", capsule(vec(0, -0.5), vec(0, 0.5), -0.3), "radius: must be between"},
		{"zero_half_extents", box(0, 0), "half_extents: must be at least"},
		{"zero_half_width", box(0, 1), "half_extents: must be at least"},
		{"zero_half_height", box(1, 0), "half_extents: must be at least"},
		{"neg_half_width", box(-1, 1), "half_extents: must be at least"},
		{"neg_half_height", box(1, -1), "half_extents: must be at least"},
		{"polygon_no_vertices", polygon(), "vertex_count: a convex polygon needs at least 3"},
		{"polygon_two_vertices", polygon(vec(-1, 0), vec(1, 0)), "vertex_count: a convex polygon needs at least 3"},
		{"polygon_collinear", polygon(vec(-1, 0), vec(0, 0), vec(1, 0)), "vertices: the points do not span"},
		{"polygon_one_point", polygon(vec(1, 1), vec(1, 1), vec(1, 1)), "vertices: the points do not span"},
		{"chain_no_points", chain(), "chain_points: a chain needs at least 4"},
		{"chain_two_points", chain(vec(0, 0), vec(5, 1)), "chain_points: a chain needs at least 4"},
		{"chain_three_points", chain(vec(-3, 0), vec(0, 0), vec(3, 0)), "chain_points: a chain needs at least 4"},
		{"chain_loop_three_points", chainLoop(vec(-3, 0), vec(0, 3), vec(3, 0)),
			"chain_points: a chain needs at least 4"},
		{"edge_equal_points", edge(vec(2, 3), vec(2, 3)), "edge_vertices: the two points must be more than"},
		{"edge_no_points", edge(vec(0, 0), vec(0, 0)), "edge_vertices: the two points must be more than"},
		{"local_offset_beyond", validationEdit(circle(0.5), func(s *physics.ColliderShape) {
			s.LocalOffset = vec(0, -beyond)
		}), "local_offset: must be within"},
		{"half_extents_beyond", box(beyond, 1), "half_extents: must be within"},
		{"capsule_center1_beyond", capsule(vec(beyond, 0), vec(0, 0.5), 0.3), "capsule_center1: must be within"},
		{"capsule_center2_beyond", capsule(vec(0, -0.5), vec(0, beyond), 0.3), "capsule_center2: must be within"},
		{"vertex_beyond", polygon(vec(0, 0), vec(1, 0), vec(0.5, beyond)), "vertices[2]: must be within"},
		{"chain_point_beyond", chain(vec(0, 0), vec(1, 0), vec(2, 0), vec(beyond, 0)),
			"chain_points[3]: must be within"},
		{"edge_vertex_beyond", edge(vec(0, 0), vec(-beyond, 0)), "edge_vertices[1]: must be within"},

		// Every slot of a shape is state, whatever the shape's type: a number that is not finite
		// may not sit in a field the type does not use.
		{"nan_in_unused_vertex", validationEdit(circle(0.5), func(s *physics.ColliderShape) {
			s.Vertices[physics.MaxPolygonVertices-1] = vec(math.NaN(), 0)
		}), fmt.Sprintf("vertices[%d]", physics.MaxPolygonVertices-1)},
		{"nan_past_vertex_count", validationEdit(polygon(triangle...), func(s *physics.ColliderShape) {
			s.Vertices[5] = vec(0, math.NaN())
		}), "vertices[5]"},
		{"inf_in_unused_edge", validationEdit(box(1, 1), func(s *physics.ColliderShape) {
			s.EdgeVertices[1] = vec(math.Inf(1), 0)
		}), "edge_vertices[1]"},
		{"nan_in_unused_capsule_center", validationEdit(box(1, 1), func(s *physics.ColliderShape) {
			s.CapsuleCenter2 = vec(0, math.NaN())
		}), "capsule_center2"},
		{"nan_in_unused_half_extents", validationEdit(circle(0.5), func(s *physics.ColliderShape) {
			s.HalfExtents = vec(math.NaN(), 0)
		}), "half_extents"},
		{"nan_in_unused_radius", validationEdit(box(1, 1), func(s *physics.ColliderShape) {
			s.Radius = math.NaN()
		}), "radius"},
		{"inf_in_unused_chain_point", validationEdit(circle(0.5), func(s *physics.ColliderShape) {
			s.ChainPoints = cardinal.ListOf(vec(0, 0), vec(math.Inf(-1), 0))
		}), "chain_points[1]"},
		{"vertex_count_past_bound_on_circle", validationEdit(circle(0.5), func(s *physics.ColliderShape) {
			s.VertexCount = physics.MaxPolygonVertices + 1
		}), "vertex_count"},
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

	negative := polygon(triangle...)
	negative.VertexCount = -1
	require.Nil(t, negative.PolygonVertices(), "a negative count yields no vertices to hand Box2D")
}

// TestValidate_ColliderShape_NonFiniteInAnyField walks every float of a shape, on every shape
// type, and requires Validate to refuse a NaN or an infinity in it and to name the field.
func TestValidate_ColliderShape_NonFiniteInAnyField(t *testing.T) {
	t.Parallel()

	for _, kind := range miscShapeTypes() {
		require.NoError(t, sampleShape(kind).Validate(), "the sample %s is valid", miscShapeName(kind))

		for _, field := range miscShapeFloatFields() {
			for _, value := range []float64{math.NaN(), math.Inf(1), math.Inf(-1)} {
				shape := sampleShape(kind)
				field.set(&shape, value)

				assert.ErrorContains(t, shape.Validate(), field.wantErr,
					"%s with %s = %v", miscShapeName(kind), field.name, value)
			}
		}
	}
}

// An over-long vertex list is a bad asset, not a bug, so it has to reach Validate and not end the
// tick. WithVertices records the count it was asked for; the array holds fewer, and that mismatch
// is what Validate reports.
func TestWithVertices_ReportsPastBoundInsteadOfPanicking(t *testing.T) {
	t.Parallel()

	tooMany := make([]physics.Vec2, physics.MaxPolygonVertices+1)

	var shape physics.ColliderShape

	require.NotPanics(t, func() {
		shape = physics.ColliderShape{ShapeType: physics.ShapeTypeConvexPolygon}.WithVertices(tooMany...)
	}, "a bad polygon must not take the shard down with it")

	require.Equal(t, physics.MaxPolygonVertices+1, shape.VertexCount)
	require.ErrorContains(t, shape.Validate(), "vertex_count")
	require.Nil(t, shape.PolygonVertices(), "no vertices are handed to Box2D")
}

func TestWithVertices_ZeroesTheUnusedTail(t *testing.T) {
	t.Parallel()

	four := physics.ColliderShape{ShapeType: physics.ShapeTypeConvexPolygon}.WithVertices(
		vec(-1, -1), vec(1, -1), vec(1, 1), vec(-1, 1),
	)
	three := four.WithVertices(vec(-1, -1), vec(1, -1), vec(0, 1))
	require.Equal(t, 3, three.VertexCount)
	require.Len(t, three.PolygonVertices(), 3)
	require.Equal(t, physics.Vec2{}, three.Vertices[3], "the fourth vertex must not survive the narrowing")
}

func TestValidate_PhysicsBody2D(t *testing.T) {
	t.Parallel()

	validBody := func(mod func(*physics.PhysicsBody2D)) physics.PhysicsBody2D {
		pb := physics.NewPhysicsBody2D(physics.BodyTypeDynamic, validationCircleShapes()...)
		if mod != nil {
			mod(&pb)
		}

		return pb
	}

	cases := []struct {
		name     string
		in       physics.PhysicsBody2D
		wantErrs []string
	}{
		{"valid_dynamic", validBody(nil), nil},
		{"zero_damping", validBody(func(p *physics.PhysicsBody2D) { p.LinearDamping = 0; p.AngularDamping = 0 }), nil},
		// Gravity may be turned off or upside down for one body.
		{"zero_gravity_scale", validBody(func(p *physics.PhysicsBody2D) { p.GravityScale = 0 }), nil},
		{"neg_gravity_scale", validBody(func(p *physics.PhysicsBody2D) { p.GravityScale = -1 }), nil},
		{"no_shapes", physics.PhysicsBody2D{BodyType: physics.BodyTypeDynamic}, []string{"shapes"}},
		{"no_shapes_from_constructor", physics.NewPhysicsBody2D(physics.BodyTypeDynamic), []string{"shapes"}},
		{"invalid_body_type", physics.PhysicsBody2D{
			BodyType: 99, Shapes: cardinal.ListOf(validationCircleShapes()...),
		}, []string{"body_type"}},
		{"zero_body_type", physics.PhysicsBody2D{
			Shapes: cardinal.ListOf(validationCircleShapes()...),
		}, []string{"body_type"}},
		{"nan_linear_damping", validBody(func(p *physics.PhysicsBody2D) { p.LinearDamping = math.NaN() }),
			[]string{"linear_damping"}},
		{"inf_angular_damping", validBody(func(p *physics.PhysicsBody2D) { p.AngularDamping = math.Inf(1) }),
			[]string{"angular_damping"}},
		{"neg_linear_damping", validBody(func(p *physics.PhysicsBody2D) { p.LinearDamping = -0.1 }),
			[]string{"linear_damping", "not negative"}},
		{"neg_angular_damping", validBody(func(p *physics.PhysicsBody2D) { p.AngularDamping = -1e-9 }),
			[]string{"angular_damping", "not negative"}},
		{"inf_gravity_scale", validBody(func(p *physics.PhysicsBody2D) { p.GravityScale = math.Inf(-1) }),
			[]string{"gravity_scale"}},
		{"nan_gravity_scale", validBody(func(p *physics.PhysicsBody2D) { p.GravityScale = math.NaN() }),
			[]string{"gravity_scale"}},
		{"invalid_shape", physics.NewPhysicsBody2D(physics.BodyTypeDynamic, physics.ColliderShape{ShapeType: 99}),
			[]string{"shapes[0]"}},
		// A body is as valid as its worst shape, and the error says which shape and which rule.
		{"second_shape_invalid", physics.NewPhysicsBody2D(physics.BodyTypeDynamic, circle(0.5), box(0, 1)),
			[]string{"shapes[1]", "half_extents: must be at least"}},
		{"shape_with_zero_radius", physics.NewPhysicsBody2D(physics.BodyTypeStatic, circle(0)),
			[]string{"shapes[0]", "radius: must be at least"}},
		{"shape_with_short_chain", physics.NewPhysicsBody2D(physics.BodyTypeStatic,
			chain(vec(-3, 0), vec(0, 0), vec(3, 0))), []string{"shapes[0]", "chain_points"}},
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

	for _, bt := range miscBodyTypes() {
		require.NoError(t, physics.NewPhysicsBody2D(bt, validationCircleShapes()...).Validate(), "body type %d", bt)
	}
}

func TestNewPhysicsBody2D_Defaults(t *testing.T) {
	t.Parallel()

	pb := physics.NewPhysicsBody2D(physics.BodyTypeDynamic, validationCircleShapes()...)
	require.Equal(t, physics.BodyTypeDynamic, pb.BodyType)
	require.InDelta(t, 1.0, pb.GravityScale, 1e-12)
	require.True(t, pb.Active)
	require.True(t, pb.Awake)
	require.True(t, pb.SleepingAllowed)
	require.False(t, pb.Bullet)
	require.False(t, pb.FixedRotation)
	require.InDelta(t, 0.0, pb.LinearDamping, 1e-12)
	require.InDelta(t, 0.0, pb.AngularDamping, 1e-12)
	require.Equal(t, 1, pb.Shapes.Len())

	multi := physics.NewPhysicsBody2D(physics.BodyTypeStatic, circle(0.5), box(1, 1))
	require.Equal(t, 2, multi.Shapes.Len())
}
