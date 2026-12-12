package physics2d_test

import (
	"context"
	"log/slog"
	"math"
	"strconv"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/pkg/box2d"
	"github.com/argus-labs/world-engine/pkg/next/cardinal"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/cardinaltest"
	physics "github.com/argus-labs/world-engine/pkg/next/cardinal/physics2d"
)

// miscPerShard runs fn with a physics.Query once on each of the harness's two shards, in a tick in
// which nothing else runs, and returns the two answers in shard order. A Box2D id carries the
// index of the world it came from, so the two shards never agree on one: a test that reads ids
// compares each shard with itself.
func miscPerShard[R any](h *worldHelper, fn func(q physics.Query) R) []R {
	h.t.Helper()

	var out []R

	h.query(func(q physics.Query) { out = append(out, fn(q)) })
	require.Len(h.t, out, 2, "the harness runs a query once on each of its two shards")

	return out
}

// miscEngineBody is what the module and Box2D hold for one entity, read through the test-only
// accessors. Everything in it is the same on both shards.
type miscEngineBody struct {
	// World says whether the shard has a Box2D world at all.
	World bool
	// Rejected is the validation error that keeps the entity out of the simulation, or "".
	Rejected string
	// Exists says whether the entity has a Box2D body. The fields below are zero when it has none.
	Exists bool

	Entity         cardinal.Entity
	Type           box2d.BodyType
	Position       physics.Vec2
	Angle          float64
	Linear         physics.Vec2
	Angular        float64
	Mass           float64
	LinearDamping  float64
	AngularDamping float64
	GravityScale   float64
	Enabled        bool
	Awake          bool
	SleepEnabled   bool
	Bullet         bool
	FixedRotation  bool
	ShapeCount     int
	// MissingShapes counts the collider slots of the entity's PhysicsBody2D, chains aside, that
	// Box2D holds no shape for. A chain slot has no shape id of its own.
	MissingShapes int
}

// finite reports whether every number Box2D holds for the body is finite.
func (b miscEngineBody) finite() bool {
	for _, v := range []float64{
		b.Position.X, b.Position.Y, b.Angle, b.Linear.X, b.Linear.Y, b.Angular, b.Mass,
	} {
		if !isFinite(v) {
			return false
		}
	}

	return true
}

// miscReadBody reads an entity's miscEngineBody. It does not build the world.
func miscReadBody(q physics.Query, id cardinal.Entity) miscEngineBody {
	out := miscEngineBody{Rejected: physics.Rejected(q, id)}

	w := physics.WorldOf(q)
	if w == nil {
		return out
	}

	out.World = true

	bodyID, ok := physics.BodyOf(q, id)
	if !ok {
		return out
	}

	pos := w.BodyPosition(bodyID)
	rot := w.BodyRotation(bodyID)
	linear := w.BodyLinearVelocity(bodyID)

	out.Exists = true
	out.Entity = cardinal.Entity(w.BodyUserData(bodyID))
	out.Type = w.BodyType(bodyID)
	out.Position = vec(pos.X, pos.Y)
	out.Angle = math.Atan2(rot.S, rot.C)
	out.Linear = vec(linear.X, linear.Y)
	out.Angular = w.BodyAngularVelocity(bodyID)
	out.Mass = w.BodyMass(bodyID)
	out.LinearDamping = w.BodyLinearDamping(bodyID)
	out.AngularDamping = w.BodyAngularDamping(bodyID)
	out.GravityScale = w.BodyGravityScale(bodyID)
	out.Enabled = w.IsBodyEnabled(bodyID)
	out.Awake = w.IsBodyAwake(bodyID)
	out.SleepEnabled = w.IsBodySleepEnabled(bodyID)
	out.Bullet = w.IsBodyBullet(bodyID)
	out.FixedRotation = w.BodyMotionLocks(bodyID).AngularZ
	out.ShapeCount = w.BodyShapeCount(bodyID)

	pb, _ := q.Bodies.Get(id)
	shapeIDs, _ := physics.ShapesOf(q, id)

	for slot, sh := range pb.Shapes.All() {
		if sh.ShapeType == physics.ShapeTypeStaticChain || sh.ShapeType == physics.ShapeTypeStaticChainLoop {
			continue
		}

		if slot >= len(shapeIDs) || !w.IsShapeValid(shapeIDs[slot]) {
			out.MissingShapes++
		}
	}

	return out
}

// miscEngineBodies reads the miscEngineBody of every listed entity in one query, and requires the
// two shards to hold the same. Use it only where the numbers are expected to be finite: two NaNs
// do not compare equal.
func miscEngineBodies(h *worldHelper, ids ...cardinal.Entity) []miscEngineBody {
	h.t.Helper()

	return queryBoth(h, func(q physics.Query) []miscEngineBody {
		out := make([]miscEngineBody, len(ids))
		for i, id := range ids {
			out[i] = miscReadBody(q, id)
		}

		return out
	})
}

// miscEngineBodyOf is miscEngineBodies for one entity.
func miscEngineBodyOf(h *worldHelper, id cardinal.Entity) miscEngineBody {
	h.t.Helper()

	return miscEngineBodies(h, id)[0]
}

// miscWorldBuilt reports whether the shards hold a Box2D world right now, without building one.
func miscWorldBuilt(h *worldHelper) bool {
	h.t.Helper()

	return queryBoth(h, func(q physics.Query) bool { return physics.WorldOf(q) != nil })
}

// miscTracked returns how many entities the module holds a record for and how many of those have
// a Box2D body.
func miscTracked(h *worldHelper) [2]int {
	h.t.Helper()

	return queryBoth(h, func(q physics.Query) [2]int {
		tracked, live := physics.TrackedCount(q)

		return [2]int{tracked, live}
	})
}

// miscShapeIDs returns an entity's Box2D shape ids by collider slot, one list per shard, or nil
// lists when it has no body.
func miscShapeIDs(h *worldHelper, id cardinal.Entity) [][]box2d.ShapeID {
	h.t.Helper()

	return miscPerShard(h, func(q physics.Query) []box2d.ShapeID {
		ids, _ := physics.ShapesOf(q, id)

		return ids
	})
}

// miscTickNoAbort runs one tick and fails the test, naming what the test was doing, if a system
// panicked. Like worldHelper.tick it then logs the tick's contact signals and checks the bodies
// spawned through the helper for numbers that are not finite.
func miscTickNoAbort(h *worldHelper, doing string) {
	h.t.Helper()

	_, err := h.w.TickErr()
	require.NoError(h.t, err, "a tick aborted while %s", doing)

	h.collect()
	h.checkFinite()
}

// miscTickNNoAbort is miscTickNoAbort n times.
func miscTickNNoAbort(h *worldHelper, n int, doing string) {
	h.t.Helper()

	for range n {
		miscTickNoAbort(h, doing)
	}
}

// miscSpawnUnwatched spawns an entity that worldHelper's per-tick finiteness check does not look
// at: a hostile body may hold a NaN from the moment it is spawned, and the module is right to
// leave it there.
func miscSpawnUnwatched(
	h *worldHelper,
	label string,
	tr physics.Transform2D,
	vel physics.Velocity2D,
	pb physics.PhysicsBody2D,
) cardinal.Entity {
	h.t.Helper()

	id := h.w.Spawn(cardinal.HostIdentity, probe{Label: label}, tr, vel, pb)
	h.labels[id] = label

	return id
}

// miscLogRecord is one record a shard's systems logged.
type miscLogRecord struct {
	Level   slog.Level
	Message string
	Attrs   map[string]slog.Value
}

// miscLogSink is a [slog.Handler] that keeps every record. Only the first of the harness's two
// shards logs, and the test's goroutine drives it, so the sink needs no lock.
type miscLogSink struct {
	records []miscLogRecord
}

func (*miscLogSink) Enabled(context.Context, slog.Level) bool { return true }

func (s *miscLogSink) Handle(_ context.Context, r slog.Record) error {
	rec := miscLogRecord{Level: r.Level, Message: r.Message, Attrs: make(map[string]slog.Value, r.NumAttrs())}

	r.Attrs(func(a slog.Attr) bool {
		rec.Attrs[a.Key] = a.Value

		return true
	})

	s.records = append(s.records, rec)

	return nil
}

func (s *miscLogSink) WithAttrs([]slog.Attr) slog.Handler { return s }

func (s *miscLogSink) WithGroup(string) slog.Handler { return s }

// about returns the records whose "entity" attribute names id.
func (s *miscLogSink) about(id cardinal.Entity) []miscLogRecord {
	var out []miscLogRecord

	for _, rec := range s.records {
		if v, ok := rec.Attrs["entity"]; ok && v.Kind() == slog.KindUint64 && v.Uint64() == uint64(id) {
			out = append(out, rec)
		}
	}

	return out
}

// miscNewWorldLogged is newWorld with the shard's log going to sink.
func miscNewWorldLogged(t testing.TB, sink slog.Handler, opts ...worldOption) *worldHelper {
	t.Helper()

	cfg := worldConfig{gravity: physics.Vec2{X: 0, Y: -10}, tickRate: tickRate}
	for _, opt := range opts {
		opt(&cfg)
	}

	h := &worldHelper{
		t:           t,
		ask:         new(func(q physics.Query)),
		labels:      make(map[cardinal.Entity]string),
		nanReported: make(map[cardinal.Entity]bool),
	}

	h.w = cardinaltest.NewWithOptions(t, cardinal.ShardOptions{TickRate: cfg.tickRate, Log: sink},
		physics.Module(physics.Config{Gravity: cfg.gravity, SubSteps: cfg.subSteps, Workers: cfg.workers}),
		probeModule(h.ask),
	)

	if cfg.initFn != nil {
		cfg.initFn(h)
	}

	return h
}

// miscUnitBox is the plain dynamic-box collider the reconcile tests share.
func miscUnitBox() physics.ColliderShape {
	return physics.ColliderShape{
		ShapeType:    physics.ShapeTypeBox,
		HalfExtents:  vec(0.5, 0.5),
		Density:      1,
		CategoryBits: 1,
		MaskBits:     maskAll,
	}
}

// miscSpawnFallingCircles spawns the falling-circles scene of the golden traces: a wide static
// floor and eight circles of growing radius and bounciness dropped from growing heights.
func miscSpawnFallingCircles(h *worldHelper) []cardinal.Entity {
	h.t.Helper()

	floorShape := withFilter(withFriction(box(20, 0.5), 0.4), 0xFFFF, 0xFFFF, 0)
	floorShape.Density = 0

	ids := []cardinal.Entity{h.spawn("floor", 0, 0, body(physics.BodyTypeStatic, floorShape))}

	for i := range 8 {
		f := float64(i)
		shape := withFilter(withRestitution(circle(0.2+0.05*f), 0.1*f), 0xFFFF, 0xFFFF, 0)

		ids = append(ids, h.spawn("circle_"+strconv.Itoa(i), -7+2*f, 5+0.5*f, body(physics.BodyTypeDynamic, shape)))
	}

	return ids
}

// miscBodyTypes lists every body type.
func miscBodyTypes() []physics.BodyType {
	return []physics.BodyType{
		physics.BodyTypeStatic, physics.BodyTypeDynamic, physics.BodyTypeKinematic, physics.BodyTypeManual,
	}
}

// miscShapeTypes lists every shape type.
func miscShapeTypes() []physics.ShapeType {
	return []physics.ShapeType{
		physics.ShapeTypeCircle, physics.ShapeTypeBox, physics.ShapeTypeConvexPolygon,
		physics.ShapeTypeStaticChain, physics.ShapeTypeStaticChainLoop,
		physics.ShapeTypeEdge, physics.ShapeTypeCapsule,
	}
}

// miscKindName names a body type in a test label.
func miscKindName(kind physics.BodyType) string {
	switch kind {
	case physics.BodyTypeStatic:
		return "static"
	case physics.BodyTypeDynamic:
		return "dynamic"
	case physics.BodyTypeKinematic:
		return "kinematic"
	case physics.BodyTypeManual:
		return "manual"
	default:
		return "kind" + strconv.Itoa(int(kind))
	}
}

// miscShapeName names a shape type in a test label.
func miscShapeName(kind physics.ShapeType) string {
	switch kind {
	case physics.ShapeTypeCircle:
		return "circle"
	case physics.ShapeTypeBox:
		return "box"
	case physics.ShapeTypeConvexPolygon:
		return "polygon"
	case physics.ShapeTypeStaticChain:
		return "chain"
	case physics.ShapeTypeStaticChainLoop:
		return "chainloop"
	case physics.ShapeTypeEdge:
		return "edge"
	case physics.ShapeTypeCapsule:
		return "capsule"
	default:
		return "shape" + strconv.Itoa(int(kind))
	}
}

// miscEngineKind is the Box2D body type a body type is simulated as.
func miscEngineKind(kind physics.BodyType) box2d.BodyType {
	switch kind {
	case physics.BodyTypeDynamic:
		return box2d.DynamicBody
	case physics.BodyTypeKinematic, physics.BodyTypeManual:
		return box2d.KinematicBody
	case physics.BodyTypeStatic:
		return box2d.StaticBody
	default:
		return box2d.StaticBody
	}
}

// miscShapeFloatField names one float of a ColliderShape: how to set it, and the field name
// Validate reports for it.
type miscShapeFloatField struct {
	name    string
	wantErr string
	set     func(s *physics.ColliderShape, v float64)
}

// miscSetChainPoint edits the first or the last point of a shape's chain, giving the shape one
// point first if it has none.
func miscSetChainPoint(s *physics.ColliderShape, last bool, edit func(p *physics.Vec2)) {
	if s.ChainPoints.Len() == 0 {
		s.ChainPoints.Append(physics.Vec2{})
	}

	i := 0
	if last {
		i = s.ChainPoints.Len() - 1
	}

	p := s.ChainPoints.At(i)
	edit(&p)
	s.ChainPoints.Set(i, p)
}

// miscShapeFloatFields lists every float a ColliderShape holds: each scalar, both coordinates of
// each point, and for the two lists of points a first and a last slot.
func miscShapeFloatFields() []miscShapeFloatField {
	const lastVertex = physics.MaxPolygonVertices - 1

	type shape = physics.ColliderShape

	return []miscShapeFloatField{
		{"local_offset.x", "local_offset", func(s *shape, v float64) { s.LocalOffset.X = v }},
		{"local_offset.y", "local_offset", func(s *shape, v float64) { s.LocalOffset.Y = v }},
		{"local_rotation", "local_rotation", func(s *shape, v float64) { s.LocalRotation = v }},
		{"radius", "radius", func(s *shape, v float64) { s.Radius = v }},
		{"half_extents.x", "half_extents", func(s *shape, v float64) { s.HalfExtents.X = v }},
		{"half_extents.y", "half_extents", func(s *shape, v float64) { s.HalfExtents.Y = v }},
		{"vertices[0].x", "vertices[0]", func(s *shape, v float64) { s.Vertices[0].X = v }},
		{"vertices[2].y", "vertices[2]", func(s *shape, v float64) { s.Vertices[2].Y = v }},
		{"vertices[last].x", "vertices[" + strconv.Itoa(lastVertex) + "]", func(s *shape, v float64) {
			s.Vertices[lastVertex].X = v
		}},
		{"chain_points[0].x", "chain_points[0]", func(s *shape, v float64) {
			miscSetChainPoint(s, false, func(p *physics.Vec2) { p.X = v })
		}},
		{"chain_points[last].y", "chain_points[", func(s *shape, v float64) {
			miscSetChainPoint(s, true, func(p *physics.Vec2) { p.Y = v })
		}},
		{"edge_vertices[0].x", "edge_vertices[0]", func(s *shape, v float64) { s.EdgeVertices[0].X = v }},
		{"edge_vertices[1].y", "edge_vertices[1]", func(s *shape, v float64) { s.EdgeVertices[1].Y = v }},
		{"capsule_center1.x", "capsule_center1", func(s *shape, v float64) { s.CapsuleCenter1.X = v }},
		{"capsule_center1.y", "capsule_center1", func(s *shape, v float64) { s.CapsuleCenter1.Y = v }},
		{"capsule_center2.x", "capsule_center2", func(s *shape, v float64) { s.CapsuleCenter2.X = v }},
		{"capsule_center2.y", "capsule_center2", func(s *shape, v float64) { s.CapsuleCenter2.Y = v }},
		{"friction", "friction", func(s *shape, v float64) { s.Friction = v }},
		{"restitution", "restitution", func(s *shape, v float64) { s.Restitution = v }},
		{"density", "density", func(s *shape, v float64) { s.Density = v }},
	}
}

// miscBits returns the bit patterns of the numbers of a transform and a velocity, so that two
// readings can be compared exactly even when they hold a NaN.
func miscBits(tr physics.Transform2D, vel physics.Velocity2D) [6]uint64 {
	return [6]uint64{
		math.Float64bits(tr.Position.X), math.Float64bits(tr.Position.Y), math.Float64bits(tr.Rotation),
		math.Float64bits(vel.Linear.X), math.Float64bits(vel.Linear.Y), math.Float64bits(vel.Angular),
	}
}

// miscMotionBits reads an entity's Transform2D and Velocity2D as miscBits.
func miscMotionBits(h *worldHelper, id cardinal.Entity) [6]uint64 {
	h.t.Helper()

	return miscBits(h.transform(id), h.velocity(id))
}
