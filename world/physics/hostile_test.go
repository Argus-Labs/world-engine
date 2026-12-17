package physics_test

import (
	"fmt"
	"math"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/world"
	"github.com/argus-labs/world-engine/world/physics"
	"github.com/argus-labs/world-engine/world/worldtest"
)

// Hostile component values. The module's contract is that Validate is its only guard: an entity
// whose components fail it has no body, and no value that passes it makes a tick abort, leaves a
// collider slot without a shape, or puts a number that is not finite into Box2D or into the
// tables. Every case here gives one entity such a value, three ways (spawned into a live world,
// written over a live body, and read by a rebuild), and holds the module to that.

// hostileExpect is what the contract says about one hostile value.
type hostileExpect uint8

const (
	// hostileEither is a value the documentation does not place: all that is asserted is that
	// Validate and the step agree, and that a body that is simulated stays finite.
	hostileEither hostileExpect = iota
	// hostileRejected is a value Validate must refuse.
	hostileRejected
	// hostileSimulated is a value Validate must accept.
	hostileSimulated
)

// hostileTicks is how long a hostile body is stepped after it appears: long enough for the ball
// dropped on it to land, and for a position to overflow if anything moved at the largest finite
// speed, which takes 60 ticks.
const hostileTicks = 80

type hostileCase struct {
	name string
	tr   physics.Transform2D
	vel  physics.Velocity2D
	pb   physics.PhysicsBody2D
	want hostileExpect
}

// hostileHome is where a hostile body stands unless its position is the hostile value: above the
// floor, under the ball that is dropped on it.
func hostileHome() physics.Transform2D {
	return physics.Transform2D{Position: vec(0, 3)}
}

// hostileBody is a case that is hostile in its PhysicsBody2D alone.
func hostileBody(name string, want hostileExpect, pb physics.PhysicsBody2D) hostileCase {
	return hostileCase{name: name, tr: hostileHome(), pb: pb, want: want}
}

// hostileShape is a case that is hostile in one shape, on a body of the given type.
func hostileShape(name string, want hostileExpect, kind physics.BodyType, shape physics.ColliderShape) hostileCase {
	return hostileBody(name, want, body(kind, shape))
}

// invalid reports whether any of the case's three components fails Validate.
func (c hostileCase) invalid() bool {
	return c.tr.Validate() != nil || c.vel.Validate() != nil || c.pb.Validate() != nil
}

// hostileScene is a floor, a witness ball away from everything, and room for one hostile body
// with a ball dropped on it.
type hostileScene struct {
	h       *worldHelper
	witness world.Entity
}

func newHostileScene(t *testing.T) *hostileScene {
	t.Helper()

	h := newWorld(t)
	h.spawn("floor", 0, -1, body(physics.BodyTypeStatic, box(30, 1)))

	sc := &hostileScene{h: h, witness: h.spawn("witness", 20, 3, body(physics.BodyTypeDynamic, circle(0.5)))}
	miscTickNNoAbort(h, 6, "stepping the scene before anything hostile is in it")

	return sc
}

// run drops a ball on the hostile body's place and steps the scene.
func (sc *hostileScene) run(doing string) {
	sc.h.t.Helper()

	sc.h.spawn("dropper", 0.05, 7, body(physics.BodyTypeDynamic, circle(0.4)))
	miscTickNNoAbort(sc.h, hostileTicks, doing)
}

// hostileView is what one shard holds after a hostile body has been stepped: the body, the
// witness, and the answers to three queries through the hostile body's place.
type hostileView struct {
	victim  miscEngineBody
	witness miscEngineBody
	ray     physics.RaycastResult
	overlap []physics.OverlapHit
	sweep   physics.CircleSweepResult
}

func (sc *hostileScene) view(victim world.Entity) []hostileView {
	sc.h.t.Helper()

	return miscPerShard(sc.h, func(q physics.Query) hostileView {
		return hostileView{
			victim:  miscReadBody(q, victim),
			witness: miscReadBody(q, sc.witness),
			ray:     q.Raycast(physics.RaycastRequest{Origin: vec(0, 14), End: vec(0, -6)}),
			overlap: q.OverlapAABB(physics.AABBOverlapRequest{Min: vec(-5, -5), Max: vec(5, 15)}),
			sweep:   q.CircleSweep(physics.CircleSweepRequest{Start: vec(-8, 3), End: vec(8, 3), Radius: 0.25}),
		}
	})
}

func hostileFinite(values ...float64) bool {
	for _, v := range values {
		if !isFinite(v) {
			return false
		}
	}

	return true
}

// rowsError is what Validate says about the entity's three components as the tables hold them
// now, or nil.
func (sc *hostileScene) rowsError(victim world.Entity) error {
	sc.h.t.Helper()

	if err := sc.h.transform(victim).Validate(); err != nil {
		return err
	}

	if err := sc.h.velocity(victim).Validate(); err != nil {
		return err
	}

	return sc.h.body(victim).Validate()
}

// check holds the module to its contract for one hostile entity: it is simulated exactly while
// its components pass Validate, a body that is simulated has a shape for every collider slot and
// holds finite numbers only, the rows of one that is not are left alone, and neither disturbs the
// witness or a query.
func (sc *hostileScene) check(t *testing.T, phase string, victim world.Entity) {
	t.Helper()

	rowsErr := sc.rowsError(victim)
	views := sc.view(victim)
	rejected := views[0].victim.Rejected != ""

	for shard, view := range views {
		got := view.victim
		require.True(t, got.World, "%s, shard %d: there is a Box2D world", phase, shard)

		if got.Rejected != "" {
			assert.False(t, got.Exists, "%s, shard %d: a rejected entity has no Box2D body", phase, shard)
		} else {
			assert.True(t, got.Exists, "%s, shard %d: an entity that is not rejected has a Box2D body", phase, shard)
			assert.True(t, got.finite(),
				"%s, shard %d: Box2D holds a number that is not finite: %+v", phase, shard, got)
			assert.Zero(t, got.MissingShapes,
				"%s, shard %d: Validate accepted a shape Box2D built nothing for", phase, shard)
		}

		assert.Equal(t, rowsErr != nil, got.Rejected != "",
			"%s, shard %d: an entity is simulated exactly while its components pass Validate, "+
				"but Validate says %v and the step's rejection is %q", phase, shard, rowsErr, got.Rejected)

		assert.True(t, view.witness.Exists, "%s, shard %d: the witness keeps its body", phase, shard)
		assert.True(t, view.witness.finite(),
			"%s, shard %d: the witness went non-finite: %+v", phase, shard, view.witness)

		sc.checkQueries(t, fmt.Sprintf("%s, shard %d", phase, shard), victim, view)
	}

	tr, vel := sc.h.transform(victim), sc.h.velocity(victim)
	if !rejected {
		assert.True(t,
			hostileFinite(tr.Position.X, tr.Position.Y, tr.Rotation, vel.Linear.X, vel.Linear.Y, vel.Angular),
			"%s: the step wrote a number that is not finite: %+v %+v", phase, tr, vel)

		return
	}

	frozen := miscBits(tr, vel)

	miscTickNNoAbort(sc.h, 2, "stepping with an entity that is not simulated")
	assert.Equal(t, frozen, miscMotionBits(sc.h, victim),
		"%s: nothing writes the rows of an entity that is not simulated", phase)
}

// checkQueries requires the answers of one shard to be finite and to leave out a body that does
// not exist.
func (*hostileScene) checkQueries(t *testing.T, phase string, victim world.Entity, view hostileView) {
	t.Helper()

	rejected := view.victim.Rejected != ""

	assert.True(t, hostileFinite(view.ray.Point.X, view.ray.Point.Y, view.ray.Normal.X, view.ray.Normal.Y,
		view.ray.Fraction), "%s: a ray answered with a number that is not finite: %+v", phase, view.ray)
	assert.True(t, hostileFinite(view.sweep.Point.X, view.sweep.Point.Y, view.sweep.Normal.X, view.sweep.Normal.Y,
		view.sweep.Fraction), "%s: a sweep answered with a number that is not finite: %+v", phase, view.sweep)

	if !rejected {
		return
	}

	assert.False(t, view.ray.Hit && view.ray.Entity == victim, "%s: a ray hit a body that does not exist", phase)
	assert.False(t, view.sweep.Hit && view.sweep.Entity == victim, "%s: a sweep hit a body that does not exist", phase)
	assert.False(t, overlapHits(view.overlap, victim), "%s: an overlap found a body that does not exist", phase)
}

// hostileRun gives one entity the hostile components three ways and checks each.
func hostileRun(t *testing.T, c hostileCase) {
	t.Helper()

	// What Validate itself says about the value, before the module sees it.
	switch c.want {
	case hostileRejected:
		require.True(t, c.invalid(), "Validate must refuse the value")
	case hostileSimulated:
		require.False(t, c.invalid(), "Validate must accept the value")
	case hostileEither:
	}

	// Spawned into a live world, and then read by a rebuild.
	sc := newHostileScene(t)
	victim := miscSpawnUnwatched(sc.h, "victim", c.tr, c.vel, c.pb)

	sc.run("stepping after a hostile body was spawned")
	sc.check(t, "spawned", victim)

	sc.h.invalidate()
	miscTickNNoAbort(sc.h, 10, "stepping a world rebuilt with a hostile body in the tables")
	sc.check(t, "spawned and rebuilt", victim)

	// Written over the components of a live body.
	sc = newHostileScene(t)
	victim = miscSpawnUnwatched(sc.h, "victim", hostileHome(), physics.Velocity2D{},
		body(physics.BodyTypeDynamic, circle(0.5)))
	miscTickNNoAbort(sc.h, 3, "stepping the body before the hostile edit")

	worldtest.Set(sc.h.w, victim, c.tr)
	worldtest.Set(sc.h.w, victim, c.vel)
	worldtest.Set(sc.h.w, victim, c.pb)

	sc.run("stepping after a hostile edit of a live body")
	sc.check(t, "edited", victim)

	// A change of material alone is set on the shapes Box2D already holds for the body.
	if sc.rowsError(victim) == nil {
		sc.h.editBody(victim, func(pb *physics.PhysicsBody2D) {
			for slot, sh := range pb.Shapes.All() {
				sh.Friction += 0.125
				pb.Shapes.Set(slot, sh)
			}
		})
		miscTickNNoAbort(sc.h, 3, "stepping after a change of friction on a hostile body")
		sc.check(t, "edited, then friction changed", victim)
	}

	// Whatever the hostile value did, valid components bring the entity back.
	worldtest.Set(sc.h.w, victim, hostileHome())
	worldtest.Set(sc.h.w, victim, physics.Velocity2D{})
	worldtest.Set(sc.h.w, victim, body(physics.BodyTypeDynamic, circle(0.5)))
	miscTickNNoAbort(sc.h, 3, "stepping after the hostile body was repaired")

	for shard, view := range sc.view(victim) {
		assert.True(t, view.victim.Exists, "repaired, shard %d: a repaired entity is simulated", shard)
		assert.Empty(t, view.victim.Rejected, "repaired, shard %d", shard)
		assert.True(t, view.victim.finite(), "repaired, shard %d: %+v", shard, view.victim)
	}
}

// hostileOldCases are the cases of the old child-process test, under their old names. The old
// plugin's Validate accepted every one of them; "accepted and simulated" or "rejected by the
// engine" was all the old test could log.
func hostileOldCases() []hostileCase {
	return []hostileCase{
		hostileShape("short-chain", hostileRejected, physics.BodyTypeStatic,
			chain(vec(-3, 0), vec(0, 0), vec(3, 0))),
		hostileShape("short-chain-loop", hostileRejected, physics.BodyTypeStatic,
			chainLoop(vec(-3, 0), vec(0, 3), vec(3, 0))),
		hostileShape("zero-radius-circle", hostileRejected, physics.BodyTypeDynamic, circle(0)),
		hostileShape("negative-radius-circle", hostileRejected, physics.BodyTypeDynamic, circle(-1)),
		hostileShape("zero-extent-box", hostileRejected, physics.BodyTypeDynamic, box(0, 0)),
		hostileShape("polygon-two-vertices", hostileRejected, physics.BodyTypeDynamic,
			polygon(vec(-1, 0), vec(1, 0))),
		hostileShape("polygon-no-vertices", hostileRejected, physics.BodyTypeDynamic, polygon()),
		// Box2D builds nothing for a capsule shorter than its linear slop. Whether such a capsule
		// is refused or built as a circle is the module's to decide; it may not be half accepted.
		hostileShape("degenerate-capsule", hostileEither, physics.BodyTypeDynamic,
			capsule(vec(0, 0), vec(0, 0), 0.5)),
		// A chain has no mass: if it is simulated, the body is dynamic in name and moved by nothing.
		// Whether Validate accepts it is pinned in one place, TestExhaustiveBodyMatrix.
		hostileShape("chain-on-dynamic-body", hostileEither, physics.BodyTypeDynamic,
			chain(vec(-3, 0), vec(-1, 0), vec(1, 0), vec(3, 0))),
	}
}

// hostileNonFiniteCases puts a NaN and both infinities in every float of the three components,
// one at a time. For a shape that is every float of every shape type, used by the type or not.
func hostileNonFiniteCases() []hostileCase {
	values := []struct {
		name  string
		value float64
	}{{"nan", math.NaN()}, {"inf", math.Inf(1)}, {"neg_inf", math.Inf(-1)}}

	bodyFields := []struct {
		name string
		set  func(c *hostileCase, v float64)
	}{
		{"position.x", func(c *hostileCase, v float64) { c.tr.Position.X = v }},
		{"position.y", func(c *hostileCase, v float64) { c.tr.Position.Y = v }},
		{"rotation", func(c *hostileCase, v float64) { c.tr.Rotation = v }},
		{"linear.x", func(c *hostileCase, v float64) { c.vel.Linear.X = v }},
		{"linear.y", func(c *hostileCase, v float64) { c.vel.Linear.Y = v }},
		{"angular", func(c *hostileCase, v float64) { c.vel.Angular = v }},
		{"linear_damping", func(c *hostileCase, v float64) { c.pb.LinearDamping = v }},
		{"angular_damping", func(c *hostileCase, v float64) { c.pb.AngularDamping = v }},
		{"gravity_scale", func(c *hostileCase, v float64) { c.pb.GravityScale = v }},
	}

	var cases []hostileCase

	for _, field := range bodyFields {
		for _, v := range values {
			c := hostileBody(field.name+"="+v.name, hostileRejected, body(physics.BodyTypeDynamic, circle(0.5)))
			field.set(&c, v.value)
			cases = append(cases, c)
		}
	}

	for _, kind := range miscShapeTypes() {
		bodyKind := physics.BodyTypeDynamic
		if kind == physics.ShapeTypeStaticChain || kind == physics.ShapeTypeStaticChainLoop ||
			kind == physics.ShapeTypeEdge {
			bodyKind = physics.BodyTypeStatic
		}

		for _, field := range miscShapeFloatFields() {
			for _, v := range values {
				shape := sampleShape(kind)
				field.set(&shape, v.value)

				cases = append(cases, hostileShape(
					miscShapeName(kind)+"/"+field.name+"="+v.name, hostileRejected, bodyKind, shape))
			}
		}
	}

	return cases
}

// hostileRejectedCases are finite values the contract refuses: no shapes, unknown enum values,
// vertex counts out of range, shapes with no extent, and coordinates past MaxCoordinate.
func hostileRejectedCases() []hostileCase {
	const (
		dynamic, static = physics.BodyTypeDynamic, physics.BodyTypeStatic
		pastCount       = physics.MaxPolygonVertices + 1
	)

	past := math.Nextafter(physics.MaxCoordinate, math.Inf(1))
	triangle := []physics.Vec2{vec(-0.5, -0.5), vec(0.5, -0.5), vec(0, 0.6)}

	edit := func(base physics.ColliderShape, f func(s *physics.ColliderShape)) physics.ColliderShape {
		f(&base)

		return base
	}

	cases := []hostileCase{
		// Empty shape lists.
		hostileBody("no-shapes-dynamic", hostileRejected, body(dynamic)),
		hostileBody("no-shapes-static", hostileRejected, body(static)),
		hostileBody("zero-value-body", hostileRejected, physics.PhysicsBody2D{}),
		hostileBody("zero-value-shape", hostileRejected, body(dynamic, physics.ColliderShape{})),
		hostileBody("valid-shape-then-zero-value-shape", hostileRejected,
			body(dynamic, circle(0.5), physics.ColliderShape{})),
		hostileBody("valid-shape-then-zero-box", hostileRejected, body(dynamic, circle(0.5), box(0, 0))),

		// Vertex counts out of range, on the type that uses them and on one that does not.
		hostileShape("vertex-count-negative", hostileRejected, dynamic,
			edit(polygon(triangle...), func(s *physics.ColliderShape) { s.VertexCount = -1 })),
		hostileShape("vertex-count-past-bound", hostileRejected, dynamic,
			edit(polygon(triangle...), func(s *physics.ColliderShape) { s.VertexCount = pastCount })),
		hostileShape("vertex-count-max-int", hostileRejected, dynamic,
			edit(polygon(triangle...), func(s *physics.ColliderShape) { s.VertexCount = math.MaxInt })),
		hostileShape("vertex-count-min-int", hostileRejected, dynamic,
			edit(polygon(triangle...), func(s *physics.ColliderShape) { s.VertexCount = math.MinInt })),
		hostileShape("vertex-count-past-bound-on-circle", hostileRejected, dynamic,
			edit(circle(0.5), func(s *physics.ColliderShape) { s.VertexCount = pastCount })),
		hostileShape("vertex-count-negative-on-box", hostileRejected, dynamic,
			edit(box(0.5, 0.5), func(s *physics.ColliderShape) { s.VertexCount = -7 })),

		// Zero and negative sizes.
		hostileShape("negative-zero-radius-circle", hostileRejected, dynamic, circle(math.Copysign(0, -1))),
		hostileShape("zero-radius-capsule", hostileRejected, dynamic, capsule(vec(0, -0.5), vec(0, 0.5), 0)),
		hostileShape("negative-radius-capsule", hostileRejected, dynamic, capsule(vec(0, -0.5), vec(0, 0.5), -0.3)),
		hostileShape("zero-width-box", hostileRejected, dynamic, box(0, 1)),
		hostileShape("zero-height-box", hostileRejected, dynamic, box(1, 0)),
		hostileShape("negative-width-box", hostileRejected, dynamic, box(-1, 1)),
		hostileShape("negative-height-box", hostileRejected, dynamic, box(1, -1)),
		hostileShape("negative-extent-box", hostileRejected, dynamic, box(-1, -1)),
		hostileShape("zero-extent-static-box", hostileRejected, static, box(0, 0)),
		hostileShape("zero-radius-sensor", hostileRejected, static, asSensor(circle(0))),

		// Polygons that span no area.
		hostileShape("polygon-one-vertex", hostileRejected, dynamic, polygon(vec(1, 1))),
		hostileShape("polygon-collinear", hostileRejected, dynamic, polygon(vec(-1, 0), vec(0, 0), vec(1, 0))),
		hostileShape("polygon-one-point-eight-times", hostileRejected, dynamic, polygon(
			vec(1, 1), vec(1, 1), vec(1, 1), vec(1, 1), vec(1, 1), vec(1, 1), vec(1, 1), vec(1, 1))),

		// Chains too short for Box2D, and an edge of no length.
		hostileShape("chain-no-points", hostileRejected, static, chain()),
		hostileShape("chain-one-point", hostileRejected, static, chain(vec(0, 0))),
		hostileShape("chain-two-points", hostileRejected, static, chain(vec(-3, 0), vec(3, 0))),
		hostileShape("chain-loop-no-points", hostileRejected, static, chainLoop()),
		hostileShape("edge-of-no-length", hostileRejected, static, edge(vec(1, 1), vec(1, 1))),
		hostileShape("edge-zero-value", hostileRejected, static, edge(vec(0, 0), vec(0, 0))),

		// Negative materials and damping.
		hostileShape("negative-friction", hostileRejected, dynamic, withFriction(circle(0.5), -0.5)),
		hostileShape("negative-restitution", hostileRejected, dynamic, withRestitution(circle(0.5), -0.5)),
		hostileShape("negative-density", hostileRejected, dynamic, withDensity(circle(0.5), -1)),
		hostileBody("negative-linear-damping", hostileRejected, func() physics.PhysicsBody2D {
			pb := body(dynamic, circle(0.5))
			pb.LinearDamping = -1

			return pb
		}()),
		hostileBody("negative-angular-damping", hostileRejected, func() physics.PhysicsBody2D {
			pb := body(dynamic, circle(0.5))
			pb.AngularDamping = -math.SmallestNonzeroFloat64

			return pb
		}()),

		// Coordinates past the bound, by one unit in the last place and by everything a float holds.
		hostileShape("local-offset-just-past-max-coordinate", hostileRejected, dynamic,
			atOffset(circle(0.5), past, 0)),
		hostileShape("local-offset-max-float", hostileRejected, dynamic, atOffset(circle(0.5), 0, -math.MaxFloat64)),
		hostileShape("radius-just-past-max-coordinate", hostileRejected, static, circle(past)),
		hostileShape("radius-max-float", hostileRejected, static, circle(math.MaxFloat64)),
		hostileShape("half-extents-max-float", hostileRejected, static, box(math.MaxFloat64, math.MaxFloat64)),
		hostileShape("vertex-max-float", hostileRejected, dynamic,
			polygon(vec(-0.5, -0.5), vec(0.5, -0.5), vec(0, math.MaxFloat64))),
		hostileShape("vertex-past-count-max-float", hostileRejected, dynamic,
			edit(polygon(triangle...), func(s *physics.ColliderShape) { s.Vertices[6] = vec(1e300, 0) })),
		hostileShape("chain-point-max-float", hostileRejected, static,
			chain(vec(-1, 0), vec(0, 0), vec(1, 0), vec(math.MaxFloat64, 0))),
		hostileShape("edge-vertex-max-float", hostileRejected, static, edge(vec(-1, 0), vec(-math.MaxFloat64, 0))),
		hostileShape("capsule-center-max-float", hostileRejected, dynamic,
			capsule(vec(0, -0.5), vec(1e300, 1e300), 0.3)),
	}

	// Unknown enum values, the zero value among them.
	for _, kind := range []physics.BodyType{0, physics.BodyTypeManual + 1, 99, 255} {
		pb := body(kind, circle(0.5))
		cases = append(cases, hostileBody(fmt.Sprintf("body-type-%d", kind), hostileRejected, pb))
	}

	for _, kind := range []physics.ShapeType{0, physics.ShapeTypeCapsule + 1, 99, 255} {
		shape := circle(0.5)
		shape.ShapeType = kind
		cases = append(cases, hostileShape(fmt.Sprintf("shape-type-%d", kind), hostileRejected, dynamic, shape))
	}

	// Positions past the bound.
	for _, pos := range []struct {
		name string
		at   physics.Vec2
	}{
		{"position-just-past-max-coordinate", vec(past, 0)},
		{"position-just-past-max-coordinate-below", vec(0, -past)},
		{"position-max-float", vec(math.MaxFloat64, math.MaxFloat64)},
		{"position-negative-max-float", vec(-math.MaxFloat64, 0)},
		{"position-1e300", vec(0, 1e300)},
	} {
		c := hostileBody(pos.name, hostileRejected, body(dynamic, circle(0.5)))
		c.tr.Position = pos.at
		cases = append(cases, c)
	}

	return cases
}

// hostileExtremeCases are finite values at the edge of what a float64 holds. Validate accepts
// most of them, and where it does the body has to be simulated with finite numbers.
func hostileExtremeCases() []hostileCase {
	const (
		dynamic, static, kinematic = physics.BodyTypeDynamic, physics.BodyTypeStatic, physics.BodyTypeKinematic
		tiny                       = math.SmallestNonzeroFloat64
		huge                       = math.MaxFloat64
		edge0                      = physics.MaxCoordinate
	)

	withBody := func(name string, kind physics.BodyType, f func(c *hostileCase)) hostileCase {
		c := hostileBody(name, hostileEither, body(kind, circle(0.5)))
		f(&c)

		return c
	}

	manyPoints := make([]physics.Vec2, 5000)
	for i := range manyPoints {
		manyPoints[i] = vec(float64(i)*0.01-25, 0.1*math.Mod(float64(i), 2))
	}

	manyShapes := make([]physics.ColliderShape, 64)
	for i := range manyShapes {
		kind := miscShapeTypes()[i%len(miscShapeTypes())]
		manyShapes[i] = atOffset(sampleShape(kind), float64(i%8), 0)
	}

	return []hostileCase{
		// Coordinates on the bound.
		withBody("position-at-max-coordinate", dynamic, func(c *hostileCase) {
			c.tr.Position = vec(edge0, edge0)
			c.want = hostileSimulated
		}),
		withBody("position-at-negative-max-coordinate", dynamic, func(c *hostileCase) {
			c.tr.Position = vec(-edge0, -edge0)
			c.want = hostileSimulated
		}),
		// A valid body that the step itself carries past the bound.
		withBody("kinematic-leaving-the-bound", kinematic, func(c *hostileCase) {
			c.tr.Position = vec(edge0-0.5, 0)
			c.vel.Linear = vec(10, 0)
			c.want = hostileSimulated
		}),
		withBody("offset-and-position-at-max-coordinate", dynamic, func(c *hostileCase) {
			c.tr.Position = vec(edge0, edge0)
			c.pb = body(dynamic, atOffset(circle(0.5), edge0, edge0))
		}),
		hostileShape("radius-at-max-coordinate", hostileEither, static, circle(edge0)),
		hostileShape("radius-at-max-coordinate-dynamic", hostileEither, dynamic, circle(edge0)),
		hostileShape("half-extents-at-max-coordinate", hostileEither, static, box(edge0, edge0)),
		hostileShape("half-extents-at-max-coordinate-dynamic", hostileEither, dynamic, box(edge0, edge0)),
		hostileShape("capsule-spanning-the-bound", hostileEither, dynamic,
			capsule(vec(-edge0, 0), vec(edge0, 0), 0.5)),
		hostileShape("chain-spanning-the-bound", hostileEither, static,
			chain(vec(-edge0, 0), vec(-1, 0.5), vec(1, 0.5), vec(edge0, 0))),
		hostileShape("edge-spanning-the-bound", hostileEither, static, edge(vec(-edge0, -edge0), vec(edge0, edge0))),

		// Angles: any finite one is accepted.
		withBody("rotation-max-float", dynamic, func(c *hostileCase) { c.tr.Rotation = huge }),
		withBody("rotation-negative-1e300", dynamic, func(c *hostileCase) { c.tr.Rotation = -1e300 }),
		hostileShape("local-rotation-max-float", hostileEither, dynamic, rotatedBy(box(0.5, 0.25), huge)),

		// Velocities.
		withBody("linear-velocity-max-float", dynamic, func(c *hostileCase) { c.vel.Linear = vec(huge, 0) }),
		withBody("linear-velocity-negative-max-float", dynamic, func(c *hostileCase) {
			c.vel.Linear = vec(-huge, -huge)
		}),
		withBody("linear-velocity-max-float-kinematic", kinematic, func(c *hostileCase) {
			c.vel.Linear = vec(huge, 0)
		}),
		withBody("linear-velocity-1e300-kinematic", kinematic, func(c *hostileCase) {
			c.vel.Linear = vec(1e300, -1e300)
		}),
		withBody("linear-velocity-1e154", dynamic, func(c *hostileCase) { c.vel.Linear = vec(1e154, 1e154) }),
		withBody("linear-velocity-1e6", dynamic, func(c *hostileCase) { c.vel.Linear = vec(1e6, -1e6) }),
		withBody("angular-velocity-max-float", dynamic, func(c *hostileCase) { c.vel.Angular = huge }),
		withBody("angular-velocity-max-float-kinematic", kinematic, func(c *hostileCase) { c.vel.Angular = -huge }),
		withBody("velocity-denormal", dynamic, func(c *hostileCase) {
			c.vel = physics.Velocity2D{Linear: vec(tiny, -tiny), Angular: tiny}
		}),
		withBody("velocity-max-float-on-static", static, func(c *hostileCase) {
			c.vel = physics.Velocity2D{Linear: vec(huge, huge), Angular: huge}
		}),
		withBody("velocity-max-float-asleep", dynamic, func(c *hostileCase) {
			c.vel.Linear = vec(0, huge)
			c.pb.Awake = false
		}),

		// Body parameters.
		withBody("linear-damping-max-float", dynamic, func(c *hostileCase) { c.pb.LinearDamping = huge }),
		withBody("angular-damping-max-float", dynamic, func(c *hostileCase) {
			c.vel.Angular = 3
			c.pb.AngularDamping = huge
		}),
		withBody("damping-denormal", dynamic, func(c *hostileCase) {
			c.pb.LinearDamping = tiny
			c.pb.AngularDamping = tiny
		}),
		withBody("gravity-scale-max-float", dynamic, func(c *hostileCase) { c.pb.GravityScale = huge }),
		withBody("gravity-scale-negative-max-float", dynamic, func(c *hostileCase) { c.pb.GravityScale = -huge }),
		withBody("gravity-scale-1e300", dynamic, func(c *hostileCase) { c.pb.GravityScale = 1e300 }),
		withBody("gravity-scale-1e150", dynamic, func(c *hostileCase) { c.pb.GravityScale = 1e150 }),
		withBody("gravity-scale-denormal", dynamic, func(c *hostileCase) { c.pb.GravityScale = tiny }),

		// Materials.
		hostileShape("density-max-float", hostileEither, dynamic, withDensity(circle(0.5), huge)),
		hostileShape("density-1e300", hostileEither, dynamic, withDensity(box(0.5, 0.5), 1e300)),
		hostileShape("density-denormal", hostileEither, dynamic, withDensity(circle(0.5), tiny)),
		hostileShape("density-1e-310", hostileEither, dynamic, withDensity(box(0.5, 0.5), 1e-310)),
		hostileShape("density-1e-300", hostileEither, dynamic, withDensity(circle(0.5), 1e-300)),
		hostileShape("density-zero-dynamic", hostileSimulated, dynamic, withDensity(circle(0.5), 0)),
		hostileShape("density-1e300-on-the-largest-circle", hostileEither, dynamic, withDensity(circle(edge0), 1e300)),
		hostileShape("friction-max-float", hostileEither, dynamic, withFriction(box(0.5, 0.5), huge)),
		hostileShape("friction-max-float-static", hostileEither, static, withFriction(box(2, 0.5), huge)),
		hostileShape("restitution-max-float", hostileEither, dynamic, withRestitution(circle(0.5), huge)),
		hostileShape("restitution-max-float-static", hostileEither, static, withRestitution(box(2, 0.5), huge)),
		hostileShape("restitution-1e300", hostileEither, dynamic, withRestitution(circle(0.5), 1e300)),
		hostileShape("restitution-100", hostileEither, dynamic, withRestitution(circle(0.5), 100)),
		hostileShape("material-denormal", hostileEither, dynamic,
			withFriction(withRestitution(circle(0.5), tiny), tiny)),

		// Sizes that are positive and next to nothing.
		hostileShape("radius-denormal", hostileEither, dynamic, circle(tiny)),
		hostileShape("radius-denormal-static", hostileEither, static, circle(tiny)),
		hostileShape("radius-1e-160", hostileEither, dynamic, circle(1e-160)),
		hostileShape("capsule-radius-denormal", hostileEither, dynamic, capsule(vec(0, -0.5), vec(0, 0.5), tiny)),
		hostileShape("capsule-point-radius-denormal", hostileEither, dynamic, capsule(vec(0, 0), vec(0, 0), tiny)),
		hostileShape("box-denormal", hostileEither, dynamic, box(tiny, tiny)),
		hostileShape("box-denormal-static", hostileEither, static, box(tiny, tiny)),
		hostileShape("box-1e-160", hostileEither, dynamic, box(1e-160, 1e-160)),
		hostileShape("box-1e-100", hostileEither, dynamic, box(1e-100, 1e-100)),
		hostileShape("box-thin-1e-300", hostileEither, dynamic, box(1e-300, 1)),
		hostileShape("box-denormal-by-max-coordinate", hostileEither, dynamic, box(tiny, edge0)),
		hostileShape("polygon-1e-3", hostileEither, dynamic, polygon(vec(0, 0), vec(1e-3, 0), vec(0, 1e-3))),
		hostileShape("polygon-1e-9", hostileEither, dynamic, polygon(vec(0, 0), vec(1e-9, 0), vec(0, 1e-9))),
		hostileShape("polygon-sliver", hostileEither, dynamic, polygon(vec(-1, 0), vec(1, 0), vec(0, 1e-9))),
		hostileShape("polygon-needle", hostileEither, dynamic, polygon(vec(-edge0, 0), vec(edge0, 0), vec(0, 0.01))),
		hostileShape("edge-one-ulp-long", hostileEither, static, edge(vec(1, 1), vec(math.Nextafter(1, 2), 1))),
		hostileShape("edge-denormal-long", hostileEither, static, edge(vec(0, 0), vec(tiny, 0))),
		hostileShape("edge-1mm-long", hostileEither, static, edge(vec(0, 0), vec(0.001, 0))),
		hostileShape("edge-1cm-long", hostileEither, static, edge(vec(0, 0), vec(0.01, 0))),
		hostileShape("capsule-1mm-long", hostileEither, dynamic, capsule(vec(0, 0), vec(0.001, 0), 0.5)),
		hostileShape("capsule-1cm-long", hostileEither, dynamic, capsule(vec(0, 0), vec(0.01, 0), 0.5)),
		hostileShape("sensor-capsule-of-no-length", hostileEither, static,
			asSensor(capsule(vec(0, 0), vec(0, 0), 0.5))),
		hostileBody("capsule-of-no-length-beside-a-circle", hostileEither,
			body(dynamic, circle(0.5), capsule(vec(1, 0), vec(1, 0), 0.25))),

		// Shapes Validate does not look into: a count that claims more vertices than were given,
		// vertices in the wrong order, a concave outline, chains that fold onto themselves.
		hostileShape("polygon-count-claims-unset-vertices", hostileEither, dynamic, func() physics.ColliderShape {
			s := polygon(vec(-0.5, -0.5), vec(0.5, -0.5), vec(0, 0.6))
			s.VertexCount = physics.MaxPolygonVertices

			return s
		}()),
		hostileShape("polygon-clockwise", hostileSimulated, dynamic,
			polygon(vec(0, 0.6), vec(0.5, -0.5), vec(-0.5, -0.5))),
		hostileShape("polygon-concave", hostileSimulated, dynamic,
			polygon(vec(-1, -1), vec(1, -1), vec(0, -0.5), vec(1, 1), vec(-1, 1))),
		hostileShape("polygon-repeated-vertices", hostileEither, dynamic,
			polygon(vec(-1, -1), vec(-1, -1), vec(1, -1), vec(1, -1), vec(0, 1), vec(0, 1))),
		hostileShape("chain-of-one-point-four-times", hostileEither, static,
			chain(vec(0, 0), vec(0, 0), vec(0, 0), vec(0, 0))),
		hostileShape("chain-loop-of-one-point-four-times", hostileEither, static,
			chainLoop(vec(0, 0), vec(0, 0), vec(0, 0), vec(0, 0))),
		hostileShape("chain-with-a-repeated-point", hostileEither, static,
			chain(vec(-2, 0), vec(0, 0), vec(0, 0), vec(2, 0))),
		hostileShape("chain-folded-back", hostileEither, static,
			chain(vec(-2, 0), vec(2, 0), vec(-2, 0), vec(2, 0))),
		hostileShape("chain-loop-collinear", hostileEither, static,
			chainLoop(vec(-2, 0), vec(-1, 0), vec(1, 0), vec(2, 0))),
		hostileShape("chain-of-5000-points", hostileSimulated, static, chain(manyPoints...)),
		hostileBody("body-of-64-shapes", hostileSimulated, body(kinematic, manyShapes...)),
		hostileShape("edge-on-dynamic-body", hostileEither, dynamic, edge(vec(-1, 0), vec(1, 0))),
		hostileShape("chain-loop-on-dynamic-body", hostileEither, dynamic,
			chainLoop(vec(-1, -1), vec(1, -1), vec(1, 1), vec(-1, 1))),

		// Filters and flags at their limits: nothing to validate, nothing that may break.
		hostileShape("filter-of-zeros", hostileSimulated, dynamic, withFilter(circle(0.5), 0, 0, 0)),
		hostileShape("group-min-int32", hostileSimulated, dynamic,
			withFilter(circle(0.5), catAll, maskAll, math.MinInt32)),
		hostileShape("group-max-int32", hostileSimulated, dynamic,
			withFilter(circle(0.5), catAll, maskAll, math.MaxInt32)),
		withBody("inactive-asleep-bullet-fixed", dynamic, func(c *hostileCase) {
			c.pb.Active, c.pb.Awake, c.pb.SleepingAllowed = false, false, false
			c.pb.Bullet, c.pb.FixedRotation = true, true
			c.want = hostileSimulated
		}),
		withBody("bullet-at-1e6", dynamic, func(c *hostileCase) {
			c.vel.Linear = vec(0, -1e6)
			c.pb.Bullet = true
		}),
	}
}

// TestHostile gives the module component values chosen to break it. The old test ran each case
// in a child process, because a bad shape could take the process down. The module's contract makes
// that unnecessary: every case is an ordinary subtest, and a tick that aborts fails it.
func TestHostile(t *testing.T) {
	t.Parallel()

	t.Run("destroy-during-contact", func(t *testing.T) {
		t.Parallel()

		h := newWorld(t)
		floor := h.spawn("floor", 0, groundY, body(physics.BodyTypeStatic, box(5, 1)))
		ball := h.spawn("ball", 0, 3, body(physics.BodyTypeDynamic, circle(0.5)))

		miscTickNNoAbort(h, 91, "dropping the ball")
		require.GreaterOrEqual(t, h.countBetween(contactBegin, ball, floor), 1,
			"the ball must be in contact before it is destroyed")
		require.True(t, h.destroy(ball))

		destroyedAt := h.w.TickNum()

		miscTickNNoAbort(h, 5, "stepping after a body in contact was destroyed")

		ends := h.eventsBetween(contactEnd, ball, floor)
		require.Len(t, ends, 1, "destroying a contacting body still reports ContactEnd, once")
		assert.Equal(t, destroyedAt+1, ends[0].tick, "the End is sent by the first step that finds the body gone")

		filter, ok := ends[0].filterFor(ball)
		require.True(t, ok)
		assert.Equal(t, physics.ShapeFilter{CategoryBits: catAll, MaskBits: maskAll}, filter,
			"the End still carries the filter of the shape that is gone")

		assert.Empty(t, h.activePairs(), "no pair is left")
		assert.Equal(t, [2]int{1, 1}, miscTracked(h), "only the floor is left in the simulation")
	})

	for _, c := range hostileOldCases() {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			hostileRun(t, c)
		})
	}

	groups := []struct {
		name  string
		cases []hostileCase
	}{
		{"non-finite", hostileNonFiniteCases()},
		{"rejected", hostileRejectedCases()},
		{"extreme", hostileExtremeCases()},
	}

	for _, group := range groups {
		t.Run(group.name, func(t *testing.T) {
			t.Parallel()

			for _, c := range group.cases {
				t.Run(c.name, func(t *testing.T) {
					t.Parallel()
					hostileRun(t, c)
				})
			}
		})
	}
}

// TestHostileQueriesAndGravity checks that non-finite query inputs return empty results without
// panicking Box2D, and non-finite Config.Gravity is rejected at world initialization rather than
// panicking during the first tick.
func TestHostileQueriesAndGravity(t *testing.T) {
	t.Parallel()

	t.Run("non-finite gravity fails world creation", func(t *testing.T) {
		t.Parallel()

		for _, g := range []physics.Vec2{
			vec(math.NaN(), 0),
			vec(0, math.NaN()),
			vec(math.Inf(1), 0),
			vec(0, math.Inf(-1)),
		} {
			_, err := world.New(physics.Module(physics.Config{Gravity: g}))
			require.ErrorIs(t, err, world.ErrInvalidOption, "gravity %v", g)
			assert.Contains(t, err.Error(), "Config.Gravity must be finite")
			assert.NotContains(t, err.Error(), "returned nil")
		}
	})

	t.Run("non-finite queries return empty safely", func(t *testing.T) {
		t.Parallel()

		h := newWorld(t, withZeroGravity())
		target := h.spawn("box", 5, 0, body(physics.BodyTypeStatic, box(1, 1)))
		h.tickN(1)

		all := &physics.QueryFilter{CategoryBits: catAll, MaskBits: maskAll}

		h.query(func(q physics.Query) {
			for _, req := range []physics.RaycastRequest{
				{Origin: vec(math.NaN(), 0), End: vec(10, 0), Filter: all},
				{Origin: vec(0, 0), End: vec(math.NaN(), 0), Filter: all},
				{Origin: vec(math.Inf(-1), 0), End: vec(10, 0), Filter: all},
				{Origin: vec(0, 0), End: vec(math.Inf(1), 0), Filter: all},
				{Origin: vec(-math.MaxFloat64, 0), End: vec(math.MaxFloat64, 0), Filter: all},
			} {
				assert.False(t, q.Raycast(req).Hit, "raycast %+v", req)
			}

			for _, req := range []physics.CircleSweepRequest{
				{Start: vec(0, 0), End: vec(10, 0), Radius: math.NaN(), Filter: all},
				{Start: vec(0, 0), End: vec(10, 0), Radius: math.Inf(1), Filter: all},
				{Start: vec(math.NaN(), 0), End: vec(10, 0), Radius: 0.5, Filter: all},
				{Start: vec(0, 0), End: vec(math.Inf(1), 0), Radius: 0.5, Filter: all},
				{Start: vec(-math.MaxFloat64, 0), End: vec(math.MaxFloat64, 0), Radius: 0.5, Filter: all},
			} {
				assert.False(t, q.CircleSweep(req).Hit, "circle sweep %+v", req)
			}

			// NaN MaxFraction clamps to 1 rather than reaching Box2D as NaN.
			hit := q.CircleSweep(physics.CircleSweepRequest{
				Start: vec(0, 0), End: vec(10, 0), Radius: 0.5, MaxFraction: math.NaN(), Filter: all,
			})
			assert.True(t, hit.Hit)
			assert.Equal(t, target, hit.Entity)

			for _, req := range []physics.AABBOverlapRequest{
				{Min: vec(math.NaN(), 0), Max: vec(10, 10), Filter: all},
				{Min: vec(0, 0), Max: vec(10, math.NaN()), Filter: all},
				{Min: vec(math.Inf(-1), -1), Max: vec(10, 1), Filter: all},
				{Min: vec(-1, -1), Max: vec(math.Inf(1), 1), Filter: all},
				{Min: vec(-math.MaxFloat64, -1), Max: vec(math.MaxFloat64, 1), Filter: all},
			} {
				hits := q.OverlapAABB(req)
				assert.NotNil(t, hits, "OverlapAABB must never return nil")
				assert.Empty(t, hits, "overlap %+v", req)
			}
		})
	})
}
