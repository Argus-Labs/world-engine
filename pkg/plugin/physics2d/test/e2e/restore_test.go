package e2e_test

import (
	"fmt"
	"math"
	"reflect"
	"slices"
	"sort"
	"strings"
	"testing"

	"github.com/argus-labs/world-engine/pkg/cardinal"
	physics "github.com/argus-labs/world-engine/pkg/plugin/physics2d"
	cardinalv1 "github.com/argus-labs/world-engine/proto/gen/go/worldengine/cardinal/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

const (
	restoreSettleTicks = 240
	restoreDriftTicks  = 120
	restoreExactTol    = 1e-12
	restoreDriftTol    = 0.25
)

// TestRestore snapshots a rich settled world, round-trips every component through MessagePack via
// EncodeState/FromProto into a fresh world (in Cardinal's real Init-then-FromProto order),
// simulates both worlds forward, and compares — once with Plugin.Reset and once without.
func TestRestore(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name  string
		reset bool
	}{
		{name: "with-plugin-reset", reset: true},
		{name: "without-plugin-reset", reset: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			// Original world: settle, snapshot, capture, then continue simulating.
			orig := newWorld(t, withInit(buildRestoreScene))
			orig.tickN(restoreSettleTicks)

			snap, err := snapshotWorld(orig.w)
			require.NoError(t, err, "snapshot world")

			atSnapshot := captureWorld(orig.w)
			orig.tickN(restoreDriftTicks)
			atEnd := captureWorld(orig.w)

			// Replacement world: Init first (via newWorld), then FromProto — Cardinal's real order.
			repl := newWorld(t, withInit(buildRestoreScene))
			require.NoError(t, restoreWorld(repl.w, snap), "restore snapshot into fresh world")

			// Capture deserialized ECS untouched before any physics tick runs.
			restoredAtStart := captureWorld(repl.w)

			if tc.reset {
				repl.p.Reset()
			}

			// First tick rebuilds (with Reset) or reconciles+steps (without Reset).
			repl.tick()
			require.NotNil(t, repl.p.Engine(), "restored world must have a live Box2D engine after tick")

			checkAwakeIsNotStale(t, atSnapshot)
			checkDeserialized(t, atSnapshot, restoredAtStart)

			// Match original's step count: after Plugin.Reset the rebuild tick did not step.
			remaining := restoreDriftTicks
			if !tc.reset {
				remaining--
			}

			repl.tickN(remaining)
			restoredAtEnd := captureWorld(repl.w)

			checkDrift(t, atEnd, restoredAtEnd)
		})
	}
}

// buildRestoreScene populates a world where every body carries non-default values (flags, gravity
// scales, damping, body types, all 7 shape types, compound shapes, high-bit and signed-group
// filters, live contacts/sensors, and an awake-drift pair) so any lost or defaulted field shows up.
func buildRestoreScene(h *worldHelper) {
	h.spawn("floor", 0, groundY, body(physics.BodyTypeStatic, withFriction(box(20, 1), 0.55)))

	for i := range 3 {
		h.spawn(fmt.Sprintf("stack-%d", i), 0, 0.5+float64(i), body(physics.BodyTypeDynamic,
			withRestitution(withFriction(box(0.5, 0.5), 0.44), 0.11)))
	}

	inactive := body(physics.BodyTypeDynamic, circle(0.5))
	inactive.Active = false
	h.spawn("flag-inactive", -30, 20, inactive)

	asleep := body(physics.BodyTypeDynamic, circle(0.5))
	asleep.Awake = false
	h.spawn("flag-asleep", -26, 20, asleep)

	noSleep := zeroG(circle(0.5))
	noSleep.SleepingAllowed = false
	h.spawn("flag-never-sleeps", -22, 20, noSleep)

	bullet := zeroG(circle(0.25))
	bullet.Bullet = true
	h.spawn("flag-bullet", -18, 20, bullet)

	locked := zeroG(box(0.5, 0.5))
	locked.FixedRotation = true
	h.spawnSpinning("flag-fixed-rotation", -14, 20, 3, locked)

	h.spawn("gravity-floor", -8, 30, body(physics.BodyTypeStatic, box(10, 1)))

	heavyG := body(physics.BodyTypeDynamic, circle(0.5))
	heavyG.GravityScale = 2.5
	h.spawn("flag-gravity-2.5", -10, 40, heavyG)

	upwards := body(physics.BodyTypeDynamic, circle(0.5))
	upwards.GravityScale = -0.75
	h.spawn("flag-gravity-negative", -6, 45, upwards)

	damped := zeroG(circle(0.5))
	damped.LinearDamping = 0.35
	damped.AngularDamping = 0.65
	h.spawnMoving("flag-damped", -2, 45, 4, 0, damped)

	h.spawn("kind-floor", 16, 50, body(physics.BodyTypeStatic, box(14, 1)))
	h.spawn("kind-static", 10, 60, body(physics.BodyTypeStatic, box(1, 1)))
	h.spawn("kind-dynamic", 14, 60, body(physics.BodyTypeDynamic, box(0.5, 0.5)))
	h.spawnMoving("kind-kinematic", 18, 65, 0.4, 0, body(physics.BodyTypeKinematic, box(0.5, 0.5)))
	h.spawnMoving("kind-manual", 24, 65, 7, -3, body(physics.BodyTypeManual, box(0.5, 0.5)))

	h.spawn("shape-floor", -24, 70, body(physics.BodyTypeStatic, box(8, 1)))
	h.spawn("shape-circle", -30, 80, body(physics.BodyTypeDynamic, circle(0.65)))
	h.spawn("shape-box", -26, 80, body(physics.BodyTypeDynamic, box(0.4, 0.7)))
	h.spawn("shape-polygon", -22, 80, body(physics.BodyTypeDynamic,
		polygon(vec(-0.6, -0.4), vec(0.6, -0.4), vec(0.3, 0.5), vec(-0.3, 0.5))))
	h.spawn("shape-capsule", -18, 80, body(physics.BodyTypeDynamic,
		capsule(vec(-0.45, 0), vec(0.45, 0), 0.28)))
	h.spawn("shape-chain", -10, 80, body(physics.BodyTypeStatic,
		chain(vec(3, 0), vec(1, 0), vec(-1, 0), vec(-3, 0))))
	h.spawn("shape-chain-loop", 0, 80, body(physics.BodyTypeStatic,
		chainLoop(vec(-2, -2), vec(-2, 2), vec(2, 2), vec(2, -2))))
	h.spawn("shape-edge", 8, 80, body(physics.BodyTypeStatic, edge(vec(-2.5, 0), vec(2.5, 0))))

	h.spawn("compound-floor", 20, 90, body(physics.BodyTypeStatic, box(6, 1)))
	h.spawn("compound", 20, 100, body(physics.BodyTypeDynamic,
		withDensity(atOffset(box(0.4, 0.4), -1.2, 0), 3),
		rotatedBy(atOffset(box(0.9, 0.15), 0, 0.6), math.Pi/6),
		withFilter(asSensor(atOffset(circle(1.1), 1.2, 0)), 1<<41, 1<<41, 0),
	))

	h.spawn("filter-high-bits", -30, 120, body(physics.BodyTypeStatic,
		withFilter(box(1, 1), 1<<40, (1<<40)|(1<<55), 0)))
	h.spawn("filter-negative-group", -24, 120, body(physics.BodyTypeStatic,
		withFilter(box(1, 1), 0x20, 0xFF, -9)))
	h.spawn("filter-positive-group", -18, 120, body(physics.BodyTypeStatic,
		withFilter(box(1, 1), 0x40, 0xFF, 12)))

	h.spawn("sensor-gate", 0, 140, body(physics.BodyTypeStatic, asSensor(box(3, 3))))

	visitor := zeroG(circle(0.5))
	visitor.SleepingAllowed = false
	h.spawn("sensor-visitor", 0, 140, visitor)

	// Awake-mirror test pair: a sleeping body woken by a bouncy falling box must have Awake=true
	// mirrored into ECS by writeback so a snapshot rebuild does not freeze it mid-air.
	h.spawn("awake-drift-floor", 40, -80, body(physics.BodyTypeStatic, box(6, 1)))
	dormant := body(physics.BodyTypeDynamic, box(0.6, 0.6))
	dormant.Awake = false
	h.spawn("awake-drift-sleeper", 40, 200, dormant)
	h.spawn("awake-drift-waker", 40, 212,
		body(physics.BodyTypeDynamic, withRestitution(box(0.6, 0.6), 0.95)))
}

// -----------------------------------------------------------------------------
// Snapshot reflection plumbing and capture comparison
// -----------------------------------------------------------------------------

type captureRow struct {
	transform physics.Transform2D
	velocity  physics.Velocity2D
	body      physics.PhysicsBody2D
}

type worldCapture struct {
	rows       map[string]captureRow
	contacts   []physics.ContactPairEntry
	singletons int
}

func (c worldCapture) labels() []string {
	out := make([]string, 0, len(c.rows))
	for k := range c.rows {
		out = append(out, k)
	}

	sort.Strings(out)

	return out
}

func captureWorld(w *cardinal.World) worldCapture {
	rows := make(map[string]captureRow)

	for row := range w.Contains[probeRow]().Iter() {
		p := row.Get[probe]()
		rows[p.Label] = captureRow{
			transform: row.Get[physics.Transform2D](),
			velocity:  row.Get[physics.Velocity2D](),
			body:      row.Get[physics.PhysicsBody2D](),
		}
	}

	var pairs []physics.ContactPairEntry

	singletons := 0
	for row := range w.Contains[singletonRow]().Iter() {
		singletons++
		pairs = slices.AppendSeq(pairs, row.Get[physics.ActiveContacts]().Pairs.Values())
	}

	return worldCapture{rows: rows, contacts: pairs, singletons: singletons}
}

func snapshotWorld(w *cardinal.World) (*cardinalv1.WorldState, error) {
	m := innerWorld(w).MethodByName("EncodeState")
	if !m.IsValid() {
		panic("ecs.World: no EncodeState method")
	}

	out := m.Call([]reflect.Value{reflect.ValueOf([]byte(nil))})

	data, ok := reflect.TypeAssert[[]byte](out[0])
	if !ok {
		return nil, fmt.Errorf("EncodeState returned %T, want []byte", out[0].Interface())
	}

	var msg cardinalv1.WorldState
	if err := proto.Unmarshal(data, &msg); err != nil {
		return nil, err
	}

	return &msg, nil
}

func restoreWorld(w *cardinal.World, state *cardinalv1.WorldState) error {
	m := innerWorld(w).MethodByName("FromProto")
	if !m.IsValid() {
		panic("ecs.World: no FromProto method")
	}

	out := m.Call([]reflect.Value{reflect.ValueOf(state)})
	if err, _ := reflect.TypeAssert[error](out[0]); err != nil {
		return err
	}

	return nil
}

// checkAwakeIsNotStale verifies that writeback mirrors Box2D's awake state back into
// PhysicsBody2D.Awake so no moving active body is persisted with Awake=false.
func checkAwakeIsNotStale(t *testing.T, at worldCapture) {
	t.Helper()

	var stale []string

	for _, label := range at.labels() {
		row := at.rows[label]
		if row.body.Awake || !row.body.Active {
			continue
		}

		speed := math.Abs(row.velocity.Linear.X) + math.Abs(row.velocity.Linear.Y)
		if speed > 0.5 {
			stale = append(stale, fmt.Sprintf("%s (Awake=false, speed=%.2f)", label, speed))
		}
	}

	assert.Empty(t, stale, "moving bodies must not carry stale Awake=false")
}

type fieldDiff struct {
	label, field, got, want string
}

func (d fieldDiff) String() string {
	return fmt.Sprintf("%s.%s: got %s, want %s", d.label, d.field, d.got, d.want)
}

func checkDeserialized(t *testing.T, want, got worldCapture) {
	t.Helper()
	require.Len(t, got.rows, len(want.rows), "restored body count")
	assert.Equal(t, 1, got.singletons, "physics singleton survives snapshot")

	diffs := compareCaptures(want, got, restoreExactTol)
	assert.Empty(t, diffs, "snapshot round-trip changed fields:\n%s", formatDiffs(diffs))
}

func checkDrift(t *testing.T, want, got worldCapture) {
	t.Helper()
	require.Len(t, got.rows, len(want.rows), "post-drift body count")

	allDiffs := compareCaptures(want, got, restoreDriftTol)

	var posDiffs, flagDiffs []fieldDiff

	for _, d := range allDiffs {
		switch {
		case strings.HasPrefix(d.field, "Transform.Position"):
			posDiffs = append(posDiffs, d)
		case strings.HasPrefix(d.field, "Body.") && !strings.HasPrefix(d.field, "Body.Shapes"):
			flagDiffs = append(flagDiffs, d)
		}
	}

	assert.Empty(t, flagDiffs, "body flags diverged:\n%s", formatDiffs(flagDiffs))
	assert.Empty(t, posDiffs, "positions diverged past %.2f m:\n%s", restoreDriftTol, formatDiffs(posDiffs))
}

func compareCaptures(want, got worldCapture, tol float64) []fieldDiff {
	var diffs []fieldDiff

	for _, label := range want.labels() {
		w := want.rows[label]

		g, ok := got.rows[label]
		if !ok {
			diffs = append(diffs, fieldDiff{label, "<body>", "missing", "present"})
			continue
		}

		diffs = append(diffs, compareCaptureRow(label, w, g, tol)...)
	}

	for _, label := range got.labels() {
		if _, ok := want.rows[label]; !ok {
			diffs = append(diffs, fieldDiff{label, "<body>", "present", "missing"})
		}
	}

	return diffs
}

func compareCaptureRow(label string, w, g captureRow, tol float64) []fieldDiff {
	var diffs []fieldDiff

	add := func(field string, got, want any) {
		diffs = append(diffs, fieldDiff{label, field, fmt.Sprint(got), fmt.Sprint(want)})
	}
	num := func(field string, got, want float64) {
		if math.Abs(got-want) > tol || math.IsNaN(got) != math.IsNaN(want) {
			add(field, got, want)
		}
	}
	boolean := func(field string, got, want bool) {
		if got != want {
			add(field, got, want)
		}
	}

	num("Transform.Position.X", g.transform.Position.X, w.transform.Position.X)
	num("Transform.Position.Y", g.transform.Position.Y, w.transform.Position.Y)
	num("Transform.Rotation", g.transform.Rotation, w.transform.Rotation)
	num("Velocity.Linear.X", g.velocity.Linear.X, w.velocity.Linear.X)
	num("Velocity.Linear.Y", g.velocity.Linear.Y, w.velocity.Linear.Y)
	num("Velocity.Angular", g.velocity.Angular, w.velocity.Angular)

	if g.body.BodyType != w.body.BodyType {
		add("Body.BodyType", g.body.BodyType, w.body.BodyType)
	}

	num("Body.LinearDamping", g.body.LinearDamping, w.body.LinearDamping)
	num("Body.AngularDamping", g.body.AngularDamping, w.body.AngularDamping)
	num("Body.GravityScale", g.body.GravityScale, w.body.GravityScale)
	boolean("Body.Active", g.body.Active, w.body.Active)
	boolean("Body.Awake", g.body.Awake, w.body.Awake)
	boolean("Body.SleepingAllowed", g.body.SleepingAllowed, w.body.SleepingAllowed)
	boolean("Body.Bullet", g.body.Bullet, w.body.Bullet)
	boolean("Body.FixedRotation", g.body.FixedRotation, w.body.FixedRotation)

	if g.body.Shapes.Len() != w.body.Shapes.Len() {
		add("Body.Shapes<len>", g.body.Shapes.Len(), w.body.Shapes.Len())
		return diffs
	}

	for i, wantShape := range w.body.Shapes.All() {
		diffs = append(diffs, compareCaptureShape(label, i, wantShape, g.body.Shapes.At(i), tol)...)
	}

	return diffs
}

func compareCaptureShape(label string, i int, w, g physics.ColliderShape, tol float64) []fieldDiff {
	var diffs []fieldDiff

	field := func(name string) string { return fmt.Sprintf("Body.Shapes[%d].%s", i, name) }
	add := func(name string, got, want any) {
		diffs = append(diffs, fieldDiff{label, field(name), fmt.Sprint(got), fmt.Sprint(want)})
	}
	num := func(name string, got, want float64) {
		if math.Abs(got-want) > tol {
			add(name, got, want)
		}
	}
	pt := func(name string, got, want physics.Vec2) {
		if math.Abs(got.X-want.X) > tol || math.Abs(got.Y-want.Y) > tol {
			add(name, got, want)
		}
	}

	if g.ShapeType != w.ShapeType {
		add("ShapeType", g.ShapeType, w.ShapeType)
	}

	if g.IsSensor != w.IsSensor {
		add("IsSensor", g.IsSensor, w.IsSensor)
	}

	pt("LocalOffset", g.LocalOffset, w.LocalOffset)
	num("LocalRotation", g.LocalRotation, w.LocalRotation)
	num("Radius", g.Radius, w.Radius)
	pt("HalfExtents", g.HalfExtents, w.HalfExtents)
	pt("CapsuleCenter1", g.CapsuleCenter1, w.CapsuleCenter1)
	pt("CapsuleCenter2", g.CapsuleCenter2, w.CapsuleCenter2)
	num("Friction", g.Friction, w.Friction)
	num("Restitution", g.Restitution, w.Restitution)
	num("Density", g.Density, w.Density)

	if g.CategoryBits != w.CategoryBits {
		add("CategoryBits", fmt.Sprintf("%#x", g.CategoryBits), fmt.Sprintf("%#x", w.CategoryBits))
	}

	if g.MaskBits != w.MaskBits {
		add("MaskBits", fmt.Sprintf("%#x", g.MaskBits), fmt.Sprintf("%#x", w.MaskBits))
	}

	if g.GroupIndex != w.GroupIndex {
		add("GroupIndex", g.GroupIndex, w.GroupIndex)
	}

	if g.VertexCount != w.VertexCount {
		add("VertexCount", g.VertexCount, w.VertexCount)
	}

	for k := range w.Vertices {
		pt(fmt.Sprintf("Vertices[%d]", k), g.Vertices[k], w.Vertices[k])
	}

	if g.ChainPoints.Len() != w.ChainPoints.Len() {
		add("ChainPoints<len>", g.ChainPoints.Len(), w.ChainPoints.Len())
	} else {
		for k, wantPt := range w.ChainPoints.All() {
			pt(fmt.Sprintf("ChainPoints[%d]", k), g.ChainPoints.At(k), wantPt)
		}
	}

	for k := range w.EdgeVertices {
		pt(fmt.Sprintf("EdgeVertices[%d]", k), g.EdgeVertices[k], w.EdgeVertices[k])
	}

	return diffs
}

func formatDiffs(diffs []fieldDiff) string {
	const maxShown = 25

	lines := make([]string, 0, min(len(diffs), maxShown)+1)
	for i, d := range diffs {
		if i == maxShown {
			lines = append(lines, fmt.Sprintf("... and %d more", len(diffs)-maxShown))
			break
		}

		lines = append(lines, d.String())
	}

	return strings.Join(lines, "\n")
}
