package physics_test

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/world"
	"github.com/argus-labs/world-engine/world/bag"
	"github.com/argus-labs/world-engine/world/msgpack"
	"github.com/argus-labs/world-engine/world/physics"
	"github.com/argus-labs/world-engine/world/worldtest"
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

// testGame is the game every test runs: a Bag, a Space, a probe table, and an Update that runs
// the test's hook and then steps the space.
type testGame struct {
	bag    *bag.Bag
	space  *physics.Space
	probes bag.Table[probe]
	// before runs in Update, before the step.
	before func(ctx *world.Context)
	// noStep makes Update skip the step.
	noStep bool
	// last is a copy of what the last step reported.
	last physics.Contacts
}

func (g *testGame) Update(ctx *world.Context) {
	if g.before != nil {
		g.before(ctx)
	}

	if g.noStep {
		g.last = physics.Contacts{}
		return
	}

	c := g.space.Step(ctx)
	g.last = physics.Contacts{
		Begin:        append([]physics.Contact(nil), c.Begin...),
		End:          append([]physics.Contact(nil), c.End...),
		TriggerBegin: append([]physics.Contact(nil), c.TriggerBegin...),
		TriggerEnd:   append([]physics.Contact(nil), c.TriggerEnd...),
	}
}

func (g *testGame) Close() error {
	g.space.Close()
	return nil
}

func (g *testGame) Snapshot(w io.Writer) error {
	var bagBuf, physBuf bytes.Buffer
	if err := g.bag.Encode(&bagBuf); err != nil {
		return err
	}

	if err := g.space.Encode(&physBuf); err != nil {
		return err
	}

	var buf []byte

	buf = msgpack.AppendArrayHeader(buf, 2)
	buf = msgpack.AppendBytes(buf, bagBuf.Bytes())
	buf = msgpack.AppendBytes(buf, physBuf.Bytes())

	_, err := w.Write(buf)

	return err
}

func (g *testGame) Restore(r io.Reader) error {
	raw, err := io.ReadAll(r)
	if err != nil {
		return err
	}

	rd := msgpack.NewReader(raw)
	if n, err := rd.ReadArrayLen(); err != nil || n != 2 {
		return errors.New("testGame: corrupt snapshot header")
	}

	bagBytes, err := rd.ReadBytesView()
	if err != nil {
		return err
	}

	physBytes, err := rd.ReadBytesView()
	if err != nil {
		return err
	}

	if err := g.bag.Decode(bytes.NewReader(bagBytes)); err != nil {
		return err
	}

	return g.space.Decode(bytes.NewReader(physBytes))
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
	tick    world.TickNum
	kind    eventKind
}

func (e loggedEvent) involves(a, b world.ID) bool {
	return (e.payload.EntityA == a && e.payload.EntityB == b) ||
		(e.payload.EntityA == b && e.payload.EntityB == a)
}

func (e loggedEvent) shapeIndexFor(id world.ID) (int, bool) {
	switch id {
	case e.payload.EntityA:
		return e.payload.ShapeA, true
	case e.payload.EntityB:
		return e.payload.ShapeB, true
	default:
		return 0, false
	}
}

func (e loggedEvent) filterFor(id world.ID) (physics.ShapeFilter, bool) {
	switch id {
	case e.payload.EntityA:
		return e.payload.FilterA, true
	case e.payload.EntityB:
		return e.payload.FilterB, true
	default:
		return physics.ShapeFilter{}, false
	}
}

func (e loggedEvent) touches(id world.ID) bool {
	return e.payload.Involves(id)
}

type worldOption func(*worldConfig)

type worldConfig struct {
	gravity  physics.Vec2
	subSteps int
	workers  int
	tickRate int
	log      slog.Handler
	initFn   func(*worldHelper)
}

func withLog(handler slog.Handler) worldOption {
	return func(c *worldConfig) { c.log = handler }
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

// worldHelper wraps a worldtest.Harness running a testGame: terse entity builders, queries, a
// log of every contact the step reported, and a check after every tick that nothing went
// non-finite.
type worldHelper struct {
	t           testing.TB
	cfg         worldConfig
	h           *worldtest.Harness[*testGame]
	g           *testGame
	events      []loggedEvent
	labels      map[world.ID]string
	nanReported map[world.ID]bool
	spawned     []world.ID
}

func newWorld(t testing.TB, opts ...worldOption) *worldHelper {
	t.Helper()

	cfg := worldConfig{gravity: physics.Vec2{X: 0, Y: -10}, tickRate: tickRate}
	for _, opt := range opts {
		opt(&cfg)
	}

	h := &worldHelper{
		t:           t,
		cfg:         cfg,
		labels:      make(map[world.ID]string),
		nanReported: make(map[world.ID]bool),
	}
	h.h = worldtest.New(t, h.factory(), h.worldOpts())
	h.g = h.h.Game()

	if cfg.initFn != nil {
		cfg.initFn(h)
	}

	return h
}

func (h *worldHelper) worldOpts() world.Options {
	opts := world.Options{TickRate: h.cfg.tickRate}
	if h.cfg.log != nil {
		opts.Logger = slog.New(h.cfg.log)
	}

	return opts
}

func (h *worldHelper) factory() func(reg *world.Registry) *testGame {
	return func(reg *world.Registry) *testGame {
		b := bag.New(reg)

		return &testGame{
			bag: b,
			space: physics.NewSpace(reg, b,
				physics.WithGravity(h.cfg.gravity),
				physics.WithSubSteps(h.cfg.subSteps),
				physics.WithWorkers(h.cfg.workers),
			),
			probes: bag.NewTable[probe](b, "probe.Probe"),
		}
	}
}

// buildRaw makes a standalone world.World without registering a per-iteration [testing.TB] cleanup
// (used by BenchmarkRestore).
func (h *worldHelper) buildRaw() (*world.World, *testGame) {
	h.t.Helper()

	w, err := world.New(world.MakeFactory(h.factory()), h.worldOpts())
	require.NoError(h.t, err)

	g, _ := w.Game().(*testGame)

	return w, g
}

func (h *worldHelper) space() *physics.Space { return h.g.space }

func (h *worldHelper) tick() {
	h.t.Helper()

	h.h.Tick()
	h.collect()
	h.checkFinite()
}

func (h *worldHelper) tickN(n int) {
	h.t.Helper()

	for range n {
		h.tick()
	}
}

// tickNum returns the last committed tick.
func (h *worldHelper) tickNum() world.TickNum { return h.h.World().TickNum() }

// do runs fn between ticks, as World.Do does.
func (h *worldHelper) do(fn func(ctx *world.Context)) {
	h.t.Helper()
	h.h.Do(fn)
}

// collect appends the contacts of the tick that just ran to the event log.
func (h *worldHelper) collect() {
	tick := h.h.World().TickNum()
	add := func(kind eventKind, cs []physics.Contact) {
		for _, c := range cs {
			h.events = append(h.events, loggedEvent{kind: kind, tick: tick, payload: c})
		}
	}

	add(contactBegin, h.g.last.Begin)
	add(contactEnd, h.g.last.End)
	add(triggerBegin, h.g.last.TriggerBegin)
	add(triggerEnd, h.g.last.TriggerEnd)
}

// restore crash-restores the world via SnapshotAndRestore: a new world, built by the same
// factory, decodes the snapshotted engine state, bag, and physics active contacts, and takes its
// place. The space of the new world builds its Box2D world from the tables, with every body awake.
func (h *worldHelper) restore() {
	h.t.Helper()

	oldWorld := h.h.World()
	before, noStep := h.g.before, h.g.noStep
	h.h = h.h.SnapshotAndRestore()
	_ = oldWorld.Close()
	h.g = h.h.Game()
	h.g.before, h.g.noStep = before, noStep
}

func (h *worldHelper) checkFinite() {
	h.t.Helper()

	for _, id := range h.spawned {
		if h.nanReported[id] || !h.alive(id) {
			continue
		}

		tr, _ := h.space().Transforms.Get(id)
		vel, _ := h.space().Velocities.Get(id)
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
		h.t.Errorf("t=%d body %q (entity %v) went non-finite: %s", h.h.World().TickNum(), h.label(id), id, bad)
	}
}

func (h *worldHelper) spawnFull(
	label string,
	t physics.Transform2D,
	v physics.Velocity2D,
	pb physics.Body2D,
) world.ID {
	h.t.Helper()

	var id world.ID

	h.do(func(ctx *world.Context) {
		id = h.g.bag.Spawn(ctx)
		h.g.probes.Set(id, probe{Label: label})
		h.space().Attach(id, t, v, pb)
	})

	h.labels[id] = label
	h.spawned = append(h.spawned, id)

	return id
}

func (h *worldHelper) spawn(label string, x, y float64, pb physics.Body2D) world.ID {
	h.t.Helper()

	return h.spawnFull(label, physics.Transform2D{Position: vec(x, y)}, physics.Velocity2D{}, pb)
}

func (h *worldHelper) spawnMoving(label string, x, y, vx, vy float64, pb physics.Body2D) world.ID {
	h.t.Helper()

	return h.spawnFull(label, physics.Transform2D{Position: vec(x, y)},
		physics.Velocity2D{Linear: vec(vx, vy)}, pb)
}

func (h *worldHelper) spawnSpinning(label string, x, y, angular float64, pb physics.Body2D) world.ID {
	h.t.Helper()

	return h.spawnFull(label, physics.Transform2D{Position: vec(x, y)},
		physics.Velocity2D{Angular: angular}, pb)
}

func (h *worldHelper) label(id world.ID) string {
	if s, ok := h.labels[id]; ok {
		return s
	}

	return fmt.Sprintf("entity#%v", id)
}

func (h *worldHelper) alive(id world.ID) bool {
	return h.g.bag.Alive(id)
}

func (h *worldHelper) transform(id world.ID) physics.Transform2D {
	h.t.Helper()

	tr, ok := h.space().Transforms.Get(id)
	require.True(h.t, ok, "%s has no Transform2D", h.label(id))

	return tr
}

func (h *worldHelper) velocity(id world.ID) physics.Velocity2D {
	h.t.Helper()

	v, ok := h.space().Velocities.Get(id)
	require.True(h.t, ok, "%s has no Velocity2D", h.label(id))

	return v
}

func (h *worldHelper) pos(id world.ID) physics.Vec2 { return h.transform(id).Position }

func (h *worldHelper) rot(id world.ID) float64 { return h.transform(id).Rotation }

func (h *worldHelper) vel(id world.ID) physics.Vec2 { return h.velocity(id).Linear }

func (h *worldHelper) angVel(id world.ID) float64 { return h.velocity(id).Angular }

func (h *worldHelper) speed(id world.ID) float64 {
	v := h.vel(id)
	return math.Hypot(v.X, v.Y)
}

// body returns a deep copy of an entity's Body2D, safe to edit.
func (h *worldHelper) body(id world.ID) physics.Body2D {
	h.t.Helper()

	pb, ok := h.space().Bodies.Get(id)
	require.True(h.t, ok, "%s has no Body2D", h.label(id))

	return cloneBody(pb)
}

func cloneBody(pb physics.Body2D) physics.Body2D {
	pb.Shapes = append([]physics.ColliderShape(nil), pb.Shapes...)
	for i := range pb.Shapes {
		pb.Shapes[i].ChainPoints = append([]physics.Vec2(nil), pb.Shapes[i].ChainPoints...)
	}

	return pb
}

func (h *worldHelper) setTransform(id world.ID, tr physics.Transform2D) {
	h.do(func(*world.Context) { h.space().Transforms.Set(id, tr) })
}

func (h *worldHelper) setVelocity(id world.ID, v physics.Velocity2D) {
	h.do(func(*world.Context) { h.space().Velocities.Set(id, v) })
}

func (h *worldHelper) setBody(id world.ID, pb physics.Body2D) {
	h.do(func(*world.Context) { h.space().Bodies.Set(id, pb) })
}

func (h *worldHelper) setPos(id world.ID, x, y float64) {
	tr := h.transform(id)
	tr.Position = vec(x, y)
	h.setTransform(id, tr)
}

func (h *worldHelper) setRot(id world.ID, radians float64) {
	tr := h.transform(id)
	tr.Rotation = radians
	h.setTransform(id, tr)
}

func (h *worldHelper) setVel(id world.ID, vx, vy float64) {
	v := h.velocity(id)
	v.Linear = vec(vx, vy)
	h.setVelocity(id, v)
}

func (h *worldHelper) editBody(id world.ID, edit func(pb *physics.Body2D)) {
	pb := h.body(id)
	edit(&pb)
	h.setBody(id, pb)
}

func (h *worldHelper) editShape0(id world.ID, edit func(sh *physics.ColliderShape)) {
	h.editBody(id, func(pb *physics.Body2D) { edit(&pb.Shapes[0]) })
}

func (h *worldHelper) destroy(id world.ID) bool {
	if !h.alive(id) {
		return false
	}

	var destroyed bool

	h.do(func(*world.Context) { destroyed = h.g.bag.Destroy(id) })

	return destroyed
}

// query runs fn with the space, between ticks.
func (h *worldHelper) query(fn func(s *physics.Space)) {
	h.t.Helper()
	fn(h.space())
}

// queryBoth runs one query against the space and returns its answer. (The name is kept from a
// harness that ran two shards.)
func queryBoth[R any](h *worldHelper, run func(s *physics.Space) R) R {
	h.t.Helper()
	return run(h.space())
}

func (h *worldHelper) raycast(fromX, fromY, toX, toY float64, filter *physics.QueryFilter) physics.RaycastResult {
	h.t.Helper()

	return h.space().Raycast(physics.RaycastRequest{Origin: vec(fromX, fromY), End: vec(toX, toY), Filter: filter})
}

func (h *worldHelper) overlapAABB(minX, minY, maxX, maxY float64, filter *physics.QueryFilter) []physics.OverlapHit {
	h.t.Helper()

	return h.space().OverlapAABB(physics.AABBOverlapRequest{Min: vec(minX, minY), Max: vec(maxX, maxY), Filter: filter})
}

func (h *worldHelper) circleSweep(
	fromX, fromY, toX, toY, radius, maxFraction float64,
	filter *physics.QueryFilter,
) physics.CircleSweepResult {
	h.t.Helper()

	return h.space().CircleSweep(physics.CircleSweepRequest{
		Start:       vec(fromX, fromY),
		End:         vec(toX, toY),
		Radius:      radius,
		Filter:      filter,
		MaxFraction: maxFraction,
	})
}

func overlapHits(hits []physics.OverlapHit, id world.ID) bool {
	for _, hit := range hits {
		if hit.Entity == id {
			return true
		}
	}

	return false
}

func (h *worldHelper) eventsBetween(kind eventKind, a, b world.ID) []loggedEvent {
	var out []loggedEvent

	for _, e := range h.events {
		if e.kind == kind && e.involves(a, b) {
			out = append(out, e)
		}
	}

	return out
}

func (h *worldHelper) countBetween(kind eventKind, a, b world.ID) int {
	return len(h.eventsBetween(kind, a, b))
}

func (h *worldHelper) countTouching(kind eventKind, id world.ID) int {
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

	return append(out, h.space().Touching()...)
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
	s.ChainPoints = points

	return s
}

func chainLoop(points ...physics.Vec2) physics.ColliderShape {
	s := baseShape(physics.ShapeTypeStaticChainLoop)
	s.ChainPoints = points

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

func body(kind physics.BodyType, shapes ...physics.ColliderShape) physics.Body2D {
	return physics.NewBody2D(kind, shapes...)
}

func ground(halfWidth float64) physics.Body2D {
	return body(physics.BodyTypeStatic, withFriction(box(halfWidth, 1.0), 0.6))
}

func zeroG(shapes ...physics.ColliderShape) physics.Body2D {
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

// hset writes one physics component of an entity between ticks.
func hset(h *worldHelper, id world.ID, v any) {
	h.t.Helper()

	switch v := v.(type) {
	case physics.Transform2D:
		h.setTransform(id, v)
	case physics.Velocity2D:
		h.setVelocity(id, v)
	case physics.Body2D:
		h.setBody(id, v)
	default:
		h.t.Fatalf("hset: %T is not a physics component", v)
	}
}
