// Package e2e_test holds headless Cardinal end-to-end tests exercising pkg/plugin/physics2d
// against Box2D's documented behavior. Every test owns an isolated cardinal.World and runs in
// parallel with no external services (no NATS, Redis, or Docker).
package e2e_test

import (
	"cmp"
	"fmt"
	"hash/fnv"
	"math"
	"os"
	"reflect"
	"slices"
	"testing"
	"time"
	"unsafe"

	"github.com/argus-labs/world-engine/pkg/cardinal"
	"github.com/argus-labs/world-engine/pkg/cardinal/snapshot"
	"github.com/argus-labs/world-engine/pkg/immutable"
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

type funcSystem func(w *cardinal.World)

func (f funcSystem) Run(w *cardinal.World) { f(w) }

// probe tags every entity spawned by e2e tests so failure diagnostics and snapshots can name
// bodies by human-readable label rather than bare entity ID.
type probe struct {
	Label string `json:"label"`
}

func (probe) Name() string { return "probe" }

type probeRow struct {
	Probe     probe
	Transform physics.Transform2D
	Velocity  physics.Velocity2D
	Body      physics.PhysicsBody2D
}

type singletonRow struct {
	Tag            physics.PhysicsSingletonTag
	ActiveContacts physics.ActiveContacts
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
// digests. It uses SnapshotRate: [math.MaxUint32] (unlike NewTestWorld's SnapshotRate: 1) so
// multi-hundred-tick physics scenes stay fast under -race.
type worldHelper struct {
	t           testing.TB
	w           *cardinal.World
	p           *physics.Plugin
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
	w.RegisterComponent[probe]()

	if cfg.initFn != nil {
		w.RegisterSystem(funcSystem(func(*cardinal.World) {
			cfg.initFn(h)
		}), cardinal.WithPhase(cardinal.Init))
	}

	h.p = physics.NewPlugin(physics.Config{
		Gravity:      cfg.gravity,
		TickRate:     tickRate,
		SubStepCount: cfg.subStepCount,
		Workers:      cfg.workers,
	})
	w.RegisterPlugin(h.p)

	w.RegisterSystem(funcSystem(func(w *cardinal.World) {
		tick := w.TickHeight()

		for e := range w.SystemEvents[physics.ContactBeginEvent]() {
			h.events = append(h.events, loggedEvent{kind: contactBegin, tick: tick, payload: e.ContactEventPayload})
		}

		for e := range w.SystemEvents[physics.ContactEndEvent]() {
			h.events = append(h.events, loggedEvent{kind: contactEnd, tick: tick, payload: e.ContactEventPayload})
		}

		for e := range w.SystemEvents[physics.TriggerBeginEvent]() {
			h.events = append(h.events, loggedEvent{kind: triggerBegin, tick: tick, payload: e.ContactEventPayload})
		}

		for e := range w.SystemEvents[physics.TriggerEndEvent]() {
			h.events = append(h.events, loggedEvent{kind: triggerEnd, tick: tick, payload: e.ContactEventPayload})
		}
	}), cardinal.WithPhase(cardinal.PostUpdate))

	initECS(w)

	return h
}

// innerWorld reaches cardinal.World's unexported *ecs.World for headless Init and snapshot tests
// (StartGame requires NATS).
func innerWorld(w *cardinal.World) reflect.Value {
	v := reflect.ValueOf(w).Elem()

	f := v.FieldByName("world")
	if !f.IsValid() {
		panic("cardinal.World: no 'world' field; headless shim needs updating")
	}

	return reflect.NewAt(f.Type(), unsafe.Pointer(f.UnsafeAddr())).Elem()
}

func initECS(w *cardinal.World) {
	m := innerWorld(w).MethodByName("Init")
	if !m.IsValid() {
		panic("ecs.World: no Init method")
	}

	m.Call(nil)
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

	for row := range h.w.Contains[probeRow]().Iter() {
		eid := row.ID()
		if h.nanReported[eid] {
			continue
		}

		tr := row.Get[physics.Transform2D]()
		vel := row.Get[physics.Velocity2D]()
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
		p := row.Get[probe]()
		h.t.Errorf("t=%d body %q (entity %v) went non-finite: %s", tick, p.Label, eid, bad)
	}
}

func (h *worldHelper) spawnFull(
	label string,
	t physics.Transform2D,
	v physics.Velocity2D,
	pb physics.PhysicsBody2D,
) cardinal.EntityID {
	row := h.w.Create[probeRow]()
	id := row.ID()
	row.Set(probe{Label: label})
	row.Set(t)
	row.Set(v)
	row.Set(pb)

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
	return h.w.Entity(id).Alive()
}

func (h *worldHelper) pos(id cardinal.EntityID) physics.Vec2 {
	return h.w.Entity(id).Get[physics.Transform2D]().Position
}

func (h *worldHelper) rot(id cardinal.EntityID) float64 {
	return h.w.Entity(id).Get[physics.Transform2D]().Rotation
}

func (h *worldHelper) vel(id cardinal.EntityID) physics.Vec2 {
	return h.w.Entity(id).Get[physics.Velocity2D]().Linear
}

func (h *worldHelper) angVel(id cardinal.EntityID) float64 {
	return h.w.Entity(id).Get[physics.Velocity2D]().Angular
}

func (h *worldHelper) speed(id cardinal.EntityID) float64 {
	v := h.vel(id)
	return math.Hypot(v.X, v.Y)
}

func (h *worldHelper) body(id cardinal.EntityID) physics.PhysicsBody2D {
	return h.w.Entity(id).Get[physics.PhysicsBody2D]()
}

func (h *worldHelper) setPos(id cardinal.EntityID, x, y float64) {
	e := h.w.Entity(id)
	tr := e.Get[physics.Transform2D]()
	tr.Position = vec(x, y)
	e.Set(tr)
}

func (h *worldHelper) setVel(id cardinal.EntityID, vx, vy float64) {
	e := h.w.Entity(id)
	v := e.Get[physics.Velocity2D]()
	v.Linear = vec(vx, vy)
	e.Set(v)
}

func (h *worldHelper) editBody(id cardinal.EntityID, edit func(pb *physics.PhysicsBody2D)) {
	e := h.w.Entity(id)
	pb := e.Get[physics.PhysicsBody2D]()
	edit(&pb)
	e.Set(pb)
}

func (h *worldHelper) editShape0(id cardinal.EntityID, edit func(sh *physics.ColliderShape)) {
	h.editBody(id, func(pb *physics.PhysicsBody2D) {
		sh := pb.Shapes.At(0)
		edit(&sh)
		pb.Shapes.Set(0, sh)
	})
}

func (h *worldHelper) destroy(id cardinal.EntityID) bool {
	return h.w.Entity(id).Destroy()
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

	for ent := range h.w.Contains[probeRow]().Iter() {
		eid := ent.ID()
		p := ent.Get[probe]()
		tr := ent.Get[physics.Transform2D]()
		vel := ent.Get[physics.Velocity2D]()
		rows = append(rows, row{
			key: fmt.Sprintf("%s/%v", p.Label, eid),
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
	s.ChainPoints = immutable.SliceOf(points...)

	return s
}

func chainLoop(points ...physics.Vec2) physics.ColliderShape {
	s := baseShape(physics.ShapeTypeStaticChainLoop)
	s.ChainPoints = immutable.SliceOf(points...)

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
