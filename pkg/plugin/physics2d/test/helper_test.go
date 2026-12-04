// Package physics2d_test holds headless Cardinal tests exercising pkg/plugin/physics2d against
// Box2D's documented behavior. Every test owns an isolated cardinal.World and runs in parallel
// with no external services (no NATS, Redis, or Docker).
package physics2d_test

import (
	"cmp"
	"fmt"
	"hash/fnv"
	"math"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/argus-labs/world-engine/pkg/cardinal"
	"github.com/argus-labs/world-engine/pkg/cardinal/snapshot"
	physics "github.com/argus-labs/world-engine/pkg/plugin/physics2d"
	"github.com/stretchr/testify/require"
)

const (
	tickRate           = 60.0
	catAll             = ^uint64(0)
	maskAll            = ^uint64(0)
	defaultDensity     = 1.0
	defaultFriction    = 0.3
	defaultRestitution = 0.0
	groundY            = -1.0
)

// TestMain silences Cardinal info/debug logs by default while preserving an explicit LOG_LEVEL
// (such as LOG_LEVEL=error passed to TestHostileChild).
func TestMain(m *testing.M) {
	if os.Getenv("LOG_LEVEL") == "" {
		_ = os.Setenv("LOG_LEVEL", "disabled")
	}

	os.Exit(m.Run())
}

// probe tags every entity spawned by e2e tests so failure diagnostics and snapshots can name
// bodies by human-readable label rather than bare entity ID.
type probe struct {
	Label string `json:"label"`
}

func (probe) Name() string { return "probe" }

// probeQuery matches every probed physics body.
type probeQuery = cardinal.QuadQuery[probe, physics.Transform2D, physics.Velocity2D, physics.PhysicsBody2D]

// probeBodies returns the query over every probed physics body in w.
func probeBodies(w *cardinal.World) probeQuery {
	return cardinal.Query4(
		w.Component[probe](),
		w.Component[physics.Transform2D](),
		w.Component[physics.Velocity2D](),
		w.Component[physics.PhysicsBody2D](),
	)
}

// physicsSingletons returns the query over the plugin's singleton entity (exactly one when healthy).
func physicsSingletons(w *cardinal.World) cardinal.PairQuery[physics.PhysicsSingletonTag, physics.ActiveContacts] {
	return cardinal.Query2(
		w.Component[physics.PhysicsSingletonTag](),
		w.Component[physics.ActiveContacts](),
	).Exact()
}

// cloneBody deep-copies pb, including every shape's ChainPoints, so the copy shares no backing
// array with ECS storage and later in-place edits to the live component cannot reach it.
func cloneBody(pb physics.PhysicsBody2D) physics.PhysicsBody2D {
	pb.Shapes = slices.Clone(pb.Shapes)
	for i := range pb.Shapes {
		pb.Shapes[i].ChainPoints = slices.Clone(pb.Shapes[i].ChainPoints)
	}

	return pb
}

type eventKind uint8

const (
	contactBegin eventKind = iota
	contactEnd
	triggerBegin
	triggerEnd
)

type loggedEvent struct {
	payload physics.ContactEventPayload
	tick    uint64
	kind    eventKind
}

func (e loggedEvent) involves(a, b cardinal.EntityID) bool {
	return (e.payload.EntityA == a && e.payload.EntityB == b) ||
		(e.payload.EntityA == b && e.payload.EntityB == a)
}

func (e loggedEvent) shapeIndexFor(id cardinal.EntityID) (int, bool) {
	switch id {
	case e.payload.EntityA:
		return e.payload.ShapeIndexA, true
	case e.payload.EntityB:
		return e.payload.ShapeIndexB, true
	default:
		return 0, false
	}
}

func (e loggedEvent) filterFor(id cardinal.EntityID) (physics.FixtureFilterBits, bool) {
	switch id {
	case e.payload.EntityA:
		return e.payload.FilterA, true
	case e.payload.EntityB:
		return e.payload.FilterB, true
	default:
		return physics.FixtureFilterBits{}, false
	}
}

func (e loggedEvent) touches(id cardinal.EntityID) bool {
	return e.payload.EntityA == id || e.payload.EntityB == id
}

type worldOption func(*worldConfig)

type worldConfig struct {
	gravity      physics.Vec2
	subStepCount int
	workers      int
	initFn       func(*worldHelper)
}

func withZeroGravity() worldOption {
	return func(c *worldConfig) { c.gravity = physics.Vec2{} }
}

func withWorkers(n int) worldOption {
	return func(c *worldConfig) { c.workers = n }
}

func withInit(fn func(*worldHelper)) worldOption {
	return func(c *worldConfig) { c.initFn = fn }
}

// worldHelper wraps a headless cardinal.World and its physics2d.Plugin, providing terse entity
// builders, queries, accumulated contact/trigger event logs, per-tick NaN checks, and state
// digests. It uses SnapshotRate: [math.MaxUint32] (unlike cardinaltest.NewTestWorld, which encodes
// a snapshot every step) so multi-hundred-tick physics scenes stay fast under -race.
type worldHelper struct {
	t           testing.TB
	w           *cardinal.World
	p           *physics.Plugin
	probes      cardinal.Component[probe]
	transforms  cardinal.Component[physics.Transform2D]
	velocities  cardinal.Component[physics.Velocity2D]
	bodies      cardinal.Component[physics.PhysicsBody2D]
	probed      probeQuery
	events      []loggedEvent
	labels      map[cardinal.EntityID]string
	nanReported map[cardinal.EntityID]bool
	ticked      int64
}

func newWorld(t testing.TB, opts ...worldOption) *worldHelper {
	t.Helper()

	cfg := worldConfig{
		gravity:      physics.Vec2{X: 0, Y: -10},
		subStepCount: 4,
	}
	for _, opt := range opts {
		opt(&cfg)
	}

	debug := false

	w, err := cardinal.NewWorld(cardinal.WorldOptions{
		Project:             "physics2d-e2e",
		ShardID:             "0",
		TickRate:            tickRate,
		SnapshotStorageType: snapshot.StorageTypeNop,
		SnapshotRate:        math.MaxUint32,
		Debug:               &debug,
	})
	require.NoError(t, err, "build world")

	h := &worldHelper{
		t:           t,
		w:           w,
		labels:      make(map[cardinal.EntityID]string),
		nanReported: make(map[cardinal.EntityID]bool),
	}

	physics.RegisterComponents(w)
	h.probes = w.RegisterComponent[probe]()
	h.transforms = w.Component[physics.Transform2D]()
	h.velocities = w.Component[physics.Velocity2D]()
	h.bodies = w.Component[physics.PhysicsBody2D]()
	h.probed = probeBodies(w)

	if cfg.initFn != nil {
		w.AddSystem(func(*cardinal.World) {
			cfg.initFn(h)
		}, cardinal.WithPhase(cardinal.Init))
	}

	h.p = physics.NewPlugin(physics.Config{
		Gravity:      cfg.gravity,
		TickRate:     tickRate,
		SubStepCount: cfg.subStepCount,
		Workers:      cfg.workers,
	})
	w.RegisterPlugin(h.p)

	w.RegisterSystem(&eventLogSystem{h: h}, cardinal.WithPhase(cardinal.PostUpdate))

	// Headless: run Init systems and close registration without StartGame (which requires NATS).
	w.Init()

	return h
}

// eventLogSystem appends every contact and trigger event of the tick to its helper's log. Its
// exported handle fields are bound by RegisterSystem.
type eventLogSystem struct {
	h *worldHelper

	ContactBegin cardinal.SystemEvent[physics.ContactBeginEvent]
	ContactEnd   cardinal.SystemEvent[physics.ContactEndEvent]
	TriggerBegin cardinal.SystemEvent[physics.TriggerBeginEvent]
	TriggerEnd   cardinal.SystemEvent[physics.TriggerEndEvent]
}

func (s *eventLogSystem) Run(w *cardinal.World) {
	h, tick := s.h, w.TickHeight()

	for e := range s.ContactBegin.All() {
		h.events = append(h.events, loggedEvent{kind: contactBegin, tick: tick, payload: e.ContactEventPayload})
	}

	for e := range s.ContactEnd.All() {
		h.events = append(h.events, loggedEvent{kind: contactEnd, tick: tick, payload: e.ContactEventPayload})
	}

	for e := range s.TriggerBegin.All() {
		h.events = append(h.events, loggedEvent{kind: triggerBegin, tick: tick, payload: e.ContactEventPayload})
	}

	for e := range s.TriggerEnd.All() {
		h.events = append(h.events, loggedEvent{kind: triggerEnd, tick: tick, payload: e.ContactEventPayload})
	}
}

func (h *worldHelper) tick() {
	h.t.Helper()

	tick := h.w.TickHeight()
	h.w.Tick(time.Unix(h.ticked, 0))
	h.ticked++
	require.NotNil(h.t, h.p.Engine(), "physics world unexpectedly nil after tick %d", tick)
	h.checkFinite(tick)
}

func (h *worldHelper) tickN(n int) {
	h.t.Helper()

	for range n {
		h.tick()
	}
}

func (h *worldHelper) checkFinite(tick uint64) {
	h.t.Helper()

	for eid, row := range h.probed.All() {
		if h.nanReported[eid] {
			continue
		}

		tr, vel := row.B, row.C
		bad := ""

		switch {
		case !isFinite(tr.Position.X) || !isFinite(tr.Position.Y):
			bad = fmt.Sprintf("position=(%v, %v)", tr.Position.X, tr.Position.Y)
		case !isFinite(tr.Rotation):
			bad = fmt.Sprintf("rotation=%v", tr.Rotation)
		case !isFinite(vel.Linear.X) || !isFinite(vel.Linear.Y):
			bad = fmt.Sprintf("velocity=(%v, %v)", vel.Linear.X, vel.Linear.Y)
		case !isFinite(vel.Angular):
			bad = fmt.Sprintf("angular=%v", vel.Angular)
		}

		if bad == "" {
			continue
		}

		h.nanReported[eid] = true
		h.t.Errorf("t=%d body %q (entity %v) went non-finite: %s", tick, row.A.Label, eid, bad)
	}
}

func (h *worldHelper) spawnFull(
	label string,
	t physics.Transform2D,
	v physics.Velocity2D,
	pb physics.PhysicsBody2D,
) cardinal.EntityID {
	id := h.w.Create()
	h.probes.Set(id, probe{Label: label})
	h.transforms.Set(id, t)
	h.velocities.Set(id, v)
	// Store a deep copy: scenes may spawn several entities from one body value, and a shared Shapes
	// backing array would let an in-place edit to one entity reach the others.
	h.bodies.Set(id, cloneBody(pb))

	h.labels[id] = label

	return id
}

func (h *worldHelper) spawn(label string, x, y float64, pb physics.PhysicsBody2D) cardinal.EntityID {
	return h.spawnFull(label, physics.Transform2D{Position: vec(x, y)}, physics.Velocity2D{}, pb)
}

func (h *worldHelper) spawnMoving(label string, x, y, vx, vy float64, pb physics.PhysicsBody2D) cardinal.EntityID {
	return h.spawnFull(label, physics.Transform2D{Position: vec(x, y)},
		physics.Velocity2D{Linear: vec(vx, vy)}, pb)
}

func (h *worldHelper) spawnSpinning(label string, x, y, angular float64, pb physics.PhysicsBody2D) cardinal.EntityID {
	return h.spawnFull(label, physics.Transform2D{Position: vec(x, y)},
		physics.Velocity2D{Angular: angular}, pb)
}

func (h *worldHelper) label(id cardinal.EntityID) string {
	if s, ok := h.labels[id]; ok {
		return s
	}

	return fmt.Sprintf("entity#%v", id)
}

func (h *worldHelper) alive(id cardinal.EntityID) bool {
	return h.w.Alive(id)
}

func (h *worldHelper) pos(id cardinal.EntityID) physics.Vec2 {
	return h.transforms.MustGet(id).Position
}

func (h *worldHelper) rot(id cardinal.EntityID) float64 {
	return h.transforms.MustGet(id).Rotation
}

func (h *worldHelper) vel(id cardinal.EntityID) physics.Vec2 {
	return h.velocities.MustGet(id).Linear
}

func (h *worldHelper) angVel(id cardinal.EntityID) float64 {
	return h.velocities.MustGet(id).Angular
}

func (h *worldHelper) speed(id cardinal.EntityID) float64 {
	v := h.vel(id)
	return math.Hypot(v.X, v.Y)
}

// body returns a deep copy of id's PhysicsBody2D, so a caller holding it across ticks keeps that
// tick's value even as the live component is edited in place.
func (h *worldHelper) body(id cardinal.EntityID) physics.PhysicsBody2D {
	return cloneBody(*h.bodies.MustGet(id))
}

func (h *worldHelper) setPos(id cardinal.EntityID, x, y float64) {
	h.transforms.MustGet(id).Position = vec(x, y)
}

func (h *worldHelper) setVel(id cardinal.EntityID, vx, vy float64) {
	h.velocities.MustGet(id).Linear = vec(vx, vy)
}

// editBody edits id's PhysicsBody2D in place; the next reconcile picks the change up.
func (h *worldHelper) editBody(id cardinal.EntityID, edit func(pb *physics.PhysicsBody2D)) {
	edit(h.bodies.MustGet(id))
}

func (h *worldHelper) editShape0(id cardinal.EntityID, edit func(sh *physics.ColliderShape)) {
	h.editBody(id, func(pb *physics.PhysicsBody2D) {
		edit(&pb.Shapes[0])
	})
}

func (h *worldHelper) destroy(id cardinal.EntityID) bool {
	return h.w.Destroy(id)
}

func (h *worldHelper) raycast(fromX, fromY, toX, toY float64, filter *physics.Filter) physics.RaycastResult {
	return h.p.Raycast(physics.RaycastRequest{
		Origin: vec(fromX, fromY),
		End:    vec(toX, toY),
		Filter: filter,
	})
}

func (h *worldHelper) overlapAABB(
	minX, minY, maxX, maxY float64,
	filter *physics.Filter,
) physics.AABBOverlapResult {
	return h.p.OverlapAABB(physics.AABBOverlapRequest{
		Min:    vec(minX, minY),
		Max:    vec(maxX, maxY),
		Filter: filter,
	})
}

func (h *worldHelper) circleSweep(
	fromX, fromY, toX, toY, radius, maxFraction float64,
	filter *physics.Filter,
) physics.CircleSweepResult {
	return h.p.CircleSweep(physics.CircleSweepRequest{
		Start:       vec(fromX, fromY),
		End:         vec(toX, toY),
		Radius:      radius,
		Filter:      filter,
		MaxFraction: maxFraction,
	})
}

func overlapHits(res physics.AABBOverlapResult, id cardinal.EntityID) bool {
	for _, hit := range res.Hits {
		if hit.Entity == id {
			return true
		}
	}

	return false
}

func (h *worldHelper) eventsBetween(kind eventKind, a, b cardinal.EntityID) []loggedEvent {
	var out []loggedEvent

	for _, e := range h.events {
		if e.kind == kind && e.involves(a, b) {
			out = append(out, e)
		}
	}

	return out
}

func (h *worldHelper) countBetween(kind eventKind, a, b cardinal.EntityID) int {
	return len(h.eventsBetween(kind, a, b))
}

func (h *worldHelper) countTouching(kind eventKind, id cardinal.EntityID) int {
	n := 0

	for _, e := range h.events {
		if e.kind == kind && e.touches(id) {
			n++
		}
	}

	return n
}

// digest hashes every surviving probe body's pose and velocity (sorted by key) with FNV-1a 64.
func (h *worldHelper) digest() (int, uint64) {
	type row struct {
		key                     string
		px, py, rot, vx, vy, av float64
	}

	var rows []row

	for eid, ent := range h.probed.All() {
		tr, vel := ent.B, ent.C
		rows = append(rows, row{
			key: fmt.Sprintf("%s/%v", ent.A.Label, eid),
			px:  tr.Position.X, py: tr.Position.Y, rot: tr.Rotation,
			vx: vel.Linear.X, vy: vel.Linear.Y, av: vel.Angular,
		})
	}

	slices.SortFunc(rows, func(a, b row) int { return cmp.Compare(a.key, b.key) })

	hasher := fnv.New64a()
	for _, r := range rows {
		fmt.Fprintf(hasher, "%s|%v|%v|%v|%v|%v|%v\n",
			r.key, r.px, r.py, r.rot, r.vx, r.vy, r.av)
	}

	return len(rows), hasher.Sum64()
}

func isFinite(v float64) bool { return !math.IsNaN(v) && !math.IsInf(v, 0) }

// -----------------------------------------------------------------------------
// Shape and body builders
// -----------------------------------------------------------------------------

func vec(x, y float64) physics.Vec2 { return physics.Vec2{X: x, Y: y} }

func baseShape(shapeType physics.ShapeType) physics.ColliderShape {
	return physics.ColliderShape{
		ShapeType:    shapeType,
		Density:      defaultDensity,
		Friction:     defaultFriction,
		Restitution:  defaultRestitution,
		CategoryBits: catAll,
		MaskBits:     maskAll,
	}
}

func circle(radius float64) physics.ColliderShape {
	s := baseShape(physics.ShapeTypeCircle)
	s.Radius = radius

	return s
}

func box(halfWidth, halfHeight float64) physics.ColliderShape {
	s := baseShape(physics.ShapeTypeBox)
	s.HalfExtents = vec(halfWidth, halfHeight)

	return s
}

func polygon(vertices ...physics.Vec2) physics.ColliderShape {
	return baseShape(physics.ShapeTypeConvexPolygon).WithVertices(vertices...)
}

func capsule(c1, c2 physics.Vec2, radius float64) physics.ColliderShape {
	s := baseShape(physics.ShapeTypeCapsule)
	s.CapsuleCenter1 = c1
	s.CapsuleCenter2 = c2
	s.Radius = radius

	return s
}

func chain(points ...physics.Vec2) physics.ColliderShape {
	s := baseShape(physics.ShapeTypeStaticChain)
	s.ChainPoints = slices.Clone(points)

	return s
}

func chainLoop(points ...physics.Vec2) physics.ColliderShape {
	s := baseShape(physics.ShapeTypeStaticChainLoop)
	s.ChainPoints = slices.Clone(points)

	return s
}

func edge(a, b physics.Vec2) physics.ColliderShape {
	s := baseShape(physics.ShapeTypeEdge)
	s.EdgeVertices = [2]physics.Vec2{a, b}

	return s
}

func withDensity(s physics.ColliderShape, density float64) physics.ColliderShape {
	s.Density = density
	return s
}

func withFriction(s physics.ColliderShape, friction float64) physics.ColliderShape {
	s.Friction = friction
	return s
}

func withRestitution(s physics.ColliderShape, restitution float64) physics.ColliderShape {
	s.Restitution = restitution
	return s
}

func withFilter(s physics.ColliderShape, category, mask uint64, group int32) physics.ColliderShape {
	s.CategoryBits = category
	s.MaskBits = mask
	s.GroupIndex = group

	return s
}

func asSensor(s physics.ColliderShape) physics.ColliderShape {
	s.IsSensor = true
	return s
}

func atOffset(s physics.ColliderShape, x, y float64) physics.ColliderShape {
	s.LocalOffset = vec(x, y)
	return s
}

func rotatedBy(s physics.ColliderShape, radians float64) physics.ColliderShape {
	s.LocalRotation = radians
	return s
}

func body(kind physics.BodyType, shapes ...physics.ColliderShape) physics.PhysicsBody2D {
	return physics.NewPhysicsBody2D(kind, shapes...)
}

func ground(halfWidth float64) physics.PhysicsBody2D {
	return body(physics.BodyTypeStatic, withFriction(box(halfWidth, 1.0), 0.6))
}

func zeroG(shapes ...physics.ColliderShape) physics.PhysicsBody2D {
	pb := body(physics.BodyTypeDynamic, shapes...)
	pb.GravityScale = 0

	return pb
}

func sampleShape(kind physics.ShapeType) physics.ColliderShape {
	switch kind {
	case physics.ShapeTypeCircle:
		return circle(0.5)
	case physics.ShapeTypeBox:
		return box(0.5, 0.5)
	case physics.ShapeTypeConvexPolygon:
		return polygon(vec(-0.5, -0.5), vec(0.5, -0.5), vec(0, 0.6))
	case physics.ShapeTypeStaticChain:
		return chain(vec(-1, 0), vec(-0.3, 0.2), vec(0.3, 0.2), vec(1, 0))
	case physics.ShapeTypeStaticChainLoop:
		return chainLoop(vec(-1, -1), vec(1, -1), vec(1, 1), vec(-1, 1))
	case physics.ShapeTypeEdge:
		return edge(vec(-1, 0), vec(1, 0))
	case physics.ShapeTypeCapsule:
		return capsule(vec(0, -0.5), vec(0, 0.5), 0.3)
	default:
		panic(fmt.Sprintf("sampleShape: unknown shape type %v", kind))
	}
}
