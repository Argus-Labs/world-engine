package physics2d_test

import (
	"fmt"
	"math"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/pkg/next/cardinal"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/cardinaltest"
	physics "github.com/argus-labs/world-engine/pkg/next/cardinal/physics2d"
)

const (
	tickRate           = 60
	catAll             = ^uint64(0)
	maskAll            = ^uint64(0)
	defaultDensity     = 1.0
	defaultFriction    = 0.3
	defaultRestitution = 0.0
	groundY            = -1.0
)

// probe labels every entity a test spawns, so a failure can name a body.
type probe struct {
	Label string
}

// querier is a system that holds a physics.Query for the test. It runs the function the test
// left in its ask field and does nothing otherwise.
type querier struct {
	Physics physics.Query
	ask     *func(q physics.Query)
}

func (s querier) Run(cardinal.Tick) {
	if *s.ask != nil {
		(*s.ask)(s.Physics)
	}
}

// probeModule holds the test's own types. It is listed after the physics module, so its system
// runs after the step.
func probeModule(ask *func(q physics.Query)) cardinal.ModuleDef {
	return cardinal.Module("probe",
		cardinal.Component[probe](),
		cardinal.System(querier{ask: ask}),
	)
}

type eventKind uint8

const (
	contactBegin eventKind = iota
	contactEnd
	triggerBegin
	triggerEnd
)

type loggedEvent struct {
	payload physics.Contact
	tick    cardinal.TickNum
	kind    eventKind
}

func (e loggedEvent) involves(a, b cardinal.Entity) bool {
	return (e.payload.EntityA == a && e.payload.EntityB == b) ||
		(e.payload.EntityA == b && e.payload.EntityB == a)
}

func (e loggedEvent) shapeIndexFor(id cardinal.Entity) (int, bool) {
	switch id {
	case e.payload.EntityA:
		return e.payload.ShapeA, true
	case e.payload.EntityB:
		return e.payload.ShapeB, true
	default:
		return 0, false
	}
}

func (e loggedEvent) filterFor(id cardinal.Entity) (physics.ShapeFilter, bool) {
	switch id {
	case e.payload.EntityA:
		return e.payload.FilterA, true
	case e.payload.EntityB:
		return e.payload.FilterB, true
	default:
		return physics.ShapeFilter{}, false
	}
}

func (e loggedEvent) touches(id cardinal.Entity) bool {
	return e.payload.Involves(id)
}

type worldOption func(*worldConfig)

type worldConfig struct {
	gravity  physics.Vec2
	subSteps int
	workers  int
	tickRate int
	initFn   func(*worldHelper)
}

func withZeroGravity() worldOption {
	return func(c *worldConfig) { c.gravity = physics.Vec2{} }
}

func withGravity(x, y float64) worldOption {
	return func(c *worldConfig) { c.gravity = vec(x, y) }
}

func withWorkers(n int) worldOption {
	return func(c *worldConfig) { c.workers = n }
}

func withTickRate(hz int) worldOption {
	return func(c *worldConfig) { c.tickRate = hz }
}

func withInit(fn func(*worldHelper)) worldOption {
	return func(c *worldConfig) { c.initFn = fn }
}

// worldHelper wraps a cardinaltest.World that runs the physics module: terse entity builders,
// queries, a log of every contact signal, and a check after every tick that nothing went
// non-finite. The harness runs every tick on two shards and compares them, so every test here is
// also a test that the module computes the same thing twice.
type worldHelper struct {
	t           testing.TB
	w           *cardinaltest.World
	ask         *func(q physics.Query)
	events      []loggedEvent
	labels      map[cardinal.Entity]string
	nanReported map[cardinal.Entity]bool
	spawned     []cardinal.Entity
}

func newWorld(t testing.TB, opts ...worldOption) *worldHelper {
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

	h.w = cardinaltest.NewWithOptions(t, cardinal.ShardOptions{TickRate: cfg.tickRate},
		physics.Module(physics.Config{Gravity: cfg.gravity, SubSteps: cfg.subSteps, Workers: cfg.workers}),
		probeModule(h.ask),
	)

	if cfg.initFn != nil {
		cfg.initFn(h)
	}

	return h
}

func (h *worldHelper) tick() {
	h.t.Helper()

	h.w.Tick()
	h.collect()
	h.checkFinite()
}

func (h *worldHelper) tickN(n int) {
	h.t.Helper()

	for range n {
		h.tick()
	}
}

// collect appends the contact signals of the tick that just ran to the event log.
func (h *worldHelper) collect() {
	tick := h.w.TickNum()

	for _, e := range cardinaltest.Signals[physics.ContactBegin](h.w) {
		h.events = append(h.events, loggedEvent{kind: contactBegin, tick: tick, payload: e.Contact})
	}

	for _, e := range cardinaltest.Signals[physics.ContactEnd](h.w) {
		h.events = append(h.events, loggedEvent{kind: contactEnd, tick: tick, payload: e.Contact})
	}

	for _, e := range cardinaltest.Signals[physics.TriggerBegin](h.w) {
		h.events = append(h.events, loggedEvent{kind: triggerBegin, tick: tick, payload: e.Contact})
	}

	for _, e := range cardinaltest.Signals[physics.TriggerEnd](h.w) {
		h.events = append(h.events, loggedEvent{kind: triggerEnd, tick: tick, payload: e.Contact})
	}
}

// invalidate makes the shard drop the Box2D world, as a snapshot tick does, on both of the
// harness's shards: restoring a snapshot of the current state changes no state and invalidates
// every derived resource.
func (h *worldHelper) invalidate() {
	h.t.Helper()
	h.w.Restore(h.w.Snapshot())
}

func (h *worldHelper) checkFinite() {
	h.t.Helper()

	for _, id := range h.spawned {
		if h.nanReported[id] || !h.w.Alive(id) {
			continue
		}

		tr, _ := cardinaltest.Get[physics.Transform2D](h.w, id)
		vel, _ := cardinaltest.Get[physics.Velocity2D](h.w, id)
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

		h.nanReported[id] = true
		h.t.Errorf("t=%d body %q (entity %v) went non-finite: %s", h.w.TickNum(), h.label(id), id, bad)
	}
}

func (h *worldHelper) spawnFull(
	label string,
	t physics.Transform2D,
	v physics.Velocity2D,
	pb physics.PhysicsBody2D,
) cardinal.Entity {
	h.t.Helper()

	id := h.w.Spawn(cardinal.HostIdentity, probe{Label: label}, t, v, pb)
	h.labels[id] = label
	h.spawned = append(h.spawned, id)

	return id
}

func (h *worldHelper) spawn(label string, x, y float64, pb physics.PhysicsBody2D) cardinal.Entity {
	h.t.Helper()

	return h.spawnFull(label, physics.Transform2D{Position: vec(x, y)}, physics.Velocity2D{}, pb)
}

func (h *worldHelper) spawnMoving(label string, x, y, vx, vy float64, pb physics.PhysicsBody2D) cardinal.Entity {
	h.t.Helper()

	return h.spawnFull(label, physics.Transform2D{Position: vec(x, y)},
		physics.Velocity2D{Linear: vec(vx, vy)}, pb)
}

func (h *worldHelper) spawnSpinning(label string, x, y, angular float64, pb physics.PhysicsBody2D) cardinal.Entity {
	h.t.Helper()

	return h.spawnFull(label, physics.Transform2D{Position: vec(x, y)},
		physics.Velocity2D{Angular: angular}, pb)
}

func (h *worldHelper) label(id cardinal.Entity) string {
	if s, ok := h.labels[id]; ok {
		return s
	}

	return fmt.Sprintf("entity#%v", id)
}

func (h *worldHelper) alive(id cardinal.Entity) bool {
	return h.w.Alive(id)
}

func (h *worldHelper) transform(id cardinal.Entity) physics.Transform2D {
	h.t.Helper()

	tr, ok := cardinaltest.Get[physics.Transform2D](h.w, id)
	require.True(h.t, ok, "%s has no Transform2D", h.label(id))

	return tr
}

func (h *worldHelper) velocity(id cardinal.Entity) physics.Velocity2D {
	h.t.Helper()

	v, ok := cardinaltest.Get[physics.Velocity2D](h.w, id)
	require.True(h.t, ok, "%s has no Velocity2D", h.label(id))

	return v
}

func (h *worldHelper) pos(id cardinal.Entity) physics.Vec2 { return h.transform(id).Position }

func (h *worldHelper) rot(id cardinal.Entity) float64 { return h.transform(id).Rotation }

func (h *worldHelper) vel(id cardinal.Entity) physics.Vec2 { return h.velocity(id).Linear }

func (h *worldHelper) angVel(id cardinal.Entity) float64 { return h.velocity(id).Angular }

func (h *worldHelper) speed(id cardinal.Entity) float64 {
	v := h.vel(id)
	return math.Hypot(v.X, v.Y)
}

func (h *worldHelper) body(id cardinal.Entity) physics.PhysicsBody2D {
	h.t.Helper()

	pb, ok := cardinaltest.Get[physics.PhysicsBody2D](h.w, id)
	require.True(h.t, ok, "%s has no PhysicsBody2D", h.label(id))

	return pb
}

func (h *worldHelper) setPos(id cardinal.Entity, x, y float64) {
	tr := h.transform(id)
	tr.Position = vec(x, y)
	cardinaltest.Set(h.w, id, tr)
}

func (h *worldHelper) setRot(id cardinal.Entity, radians float64) {
	tr := h.transform(id)
	tr.Rotation = radians
	cardinaltest.Set(h.w, id, tr)
}

func (h *worldHelper) setVel(id cardinal.Entity, vx, vy float64) {
	v := h.velocity(id)
	v.Linear = vec(vx, vy)
	cardinaltest.Set(h.w, id, v)
}

func (h *worldHelper) editBody(id cardinal.Entity, edit func(pb *physics.PhysicsBody2D)) {
	pb := h.body(id)
	edit(&pb)
	cardinaltest.Set(h.w, id, pb)
}

func (h *worldHelper) editShape0(id cardinal.Entity, edit func(sh *physics.ColliderShape)) {
	h.editBody(id, func(pb *physics.PhysicsBody2D) {
		sh := pb.Shapes.At(0)
		edit(&sh)
		pb.Shapes.Set(0, sh)
	})
}

func (h *worldHelper) destroy(id cardinal.Entity) bool {
	if !h.w.Alive(id) {
		return false
	}

	h.w.Destroy(id)

	return true
}

// query runs fn with a physics.Query, in a tick in which nothing else runs: no step. The harness
// runs it once on each of its two shards.
func (h *worldHelper) query(fn func(q physics.Query)) {
	h.t.Helper()

	*h.ask = fn
	cardinaltest.RunSystem[querier](h.w)
	*h.ask = nil
}

// queryBoth runs one query on both shards and requires that they answer alike.
func queryBoth[R any](h *worldHelper, run func(q physics.Query) R) R {
	h.t.Helper()

	var results []R

	h.query(func(q physics.Query) { results = append(results, run(q)) })
	require.NotEmpty(h.t, results)

	for _, r := range results[1:] {
		require.Equal(h.t, results[0], r, "the two shards answered a query differently")
	}

	return results[0]
}

func (h *worldHelper) raycast(fromX, fromY, toX, toY float64, filter *physics.QueryFilter) physics.RaycastResult {
	h.t.Helper()

	return queryBoth(h, func(q physics.Query) physics.RaycastResult {
		return q.Raycast(physics.RaycastRequest{Origin: vec(fromX, fromY), End: vec(toX, toY), Filter: filter})
	})
}

func (h *worldHelper) overlapAABB(minX, minY, maxX, maxY float64, filter *physics.QueryFilter) []physics.OverlapHit {
	h.t.Helper()

	return queryBoth(h, func(q physics.Query) []physics.OverlapHit {
		return q.OverlapAABB(physics.AABBOverlapRequest{Min: vec(minX, minY), Max: vec(maxX, maxY), Filter: filter})
	})
}

func (h *worldHelper) circleSweep(
	fromX, fromY, toX, toY, radius, maxFraction float64,
	filter *physics.QueryFilter,
) physics.CircleSweepResult {
	h.t.Helper()

	return queryBoth(h, func(q physics.Query) physics.CircleSweepResult {
		return q.CircleSweep(physics.CircleSweepRequest{
			Start:       vec(fromX, fromY),
			End:         vec(toX, toY),
			Radius:      radius,
			Filter:      filter,
			MaxFraction: maxFraction,
		})
	})
}

func overlapHits(hits []physics.OverlapHit, id cardinal.Entity) bool {
	for _, hit := range hits {
		if hit.Entity == id {
			return true
		}
	}

	return false
}

func (h *worldHelper) eventsBetween(kind eventKind, a, b cardinal.Entity) []loggedEvent {
	var out []loggedEvent

	for _, e := range h.events {
		if e.kind == kind && e.involves(a, b) {
			out = append(out, e)
		}
	}

	return out
}

func (h *worldHelper) countBetween(kind eventKind, a, b cardinal.Entity) int {
	return len(h.eventsBetween(kind, a, b))
}

func (h *worldHelper) countTouching(kind eventKind, id cardinal.Entity) int {
	n := 0

	for _, e := range h.events {
		if e.kind == kind && e.touches(id) {
			n++
		}
	}

	return n
}

func (h *worldHelper) activePairs() []physics.ContactPair {
	var out []physics.ContactPair

	for _, p := range cardinaltest.GetSingleton[physics.ActiveContacts](h.w).Pairs.All() {
		out = append(out, p)
	}

	return out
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
	s.ChainPoints = cardinal.ListOf(points...)

	return s
}

func chainLoop(points ...physics.Vec2) physics.ColliderShape {
	s := baseShape(physics.ShapeTypeStaticChainLoop)
	s.ChainPoints = cardinal.ListOf(points...)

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
