package physics2d_test

// The C reference.
//
// The files under testdata/cbox2d are the old plugin's golden fixtures, byte for byte: the six
// scenes of golden_trace_test.go as the C build of Box2D v3.2.0 simulated them (cgo, float32),
// recorded before that backend was removed. They are the only record in this repository of what
// code that is not pkg/box2d computes for a whole scene: every body's pose and velocity at every
// tenth tick, every contact and trigger event with its tick, and the results of the queries. The
// golden files of golden_trace_test.go cannot stand in for them: those are written by the module
// and prove that it agrees with itself.
//
// So this test has no update mode, and nothing may write these files. A difference means that the
// module, or pkg/box2d under it, no longer simulates what Box2D does.
//
// What is compared, as the old plugin's test compared it: the events exactly, tick for tick, and
// every number to cboxDelta. Two things differ from the old plugin, and the test accounts for
// both instead of loosening anything:
//
//   - The old plugin made a body's rotation with Box2D's approximate MakeRot, as the C build did,
//     so the two polygons of capsule_chain_ground did not start at 0.2 and 0.5 rad but at
//     0.20165 and 0.50067. The module converts an angle exactly. The scene is started here at
//     the angles the C build really started from (cboxStartAngle); started at 0.2 and 0.5, the
//     polygons tumble into the capsules a tick apart and bodies end up to 2.4 cm away. No other
//     scene starts a body turned.
//   - The old plugin sent one begin for every Box2D contact. A chain is one collider slot and
//     many Box2D segments, so a capsule that rolls from one segment of the terrain onto the next
//     began twice against the same slot. The module sends a Begin when a pair of collider slots
//     starts touching and an End when it stops, once. The fixture's events are counted per pair
//     (cboxRun.expectedSignals) to say what the module must send.

import (
	"cmp"
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/pkg/box2d"
	"github.com/argus-labs/world-engine/pkg/next/cardinal"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/detmath"
	physics "github.com/argus-labs/world-engine/pkg/next/cardinal/physics2d"
)

const (
	// cboxDelta is how far a number may be from the one the C build recorded. The C build computed
	// in float32 and the module computes in float64, so trajectories part a little: by 2e-4 at
	// most in five of the scenes, and by 2.4e-3 (a velocity) in capsule_chain_ground, where
	// bodies stacking on a chain are the most sensitive to rounding. It is the old test's
	// tolerance, and is not to be widened to make a failure go away.
	cboxDelta = 1e-2
	// cboxSampleEvery is how often, in ticks, the fixtures sample the bodies and run the queries.
	// The last tick is sampled too.
	cboxSampleEvery = 10
)

// cboxTrace is one fixture: what the C build computed for one scene.
type cboxTrace struct {
	Scenario  string      `json:"scenario"`
	TickCount int         `json:"tick_count"`
	Frames    []cboxFrame `json:"frames"`
	Events    []cboxEvent `json:"events"`
	Queries   []cboxQuery `json:"queries"`
}

// cboxFrame is every body of the scene after one tick, in entity order.
type cboxFrame struct {
	Tick   int        `json:"tick"`
	Bodies []cboxBody `json:"bodies"`
}

// cboxBody is one body in a frame. The numbers are float64 in the shortest decimal form that
// reads back exactly.
type cboxBody struct {
	Entity   uint32 `json:"entity"`
	Role     string `json:"role"`
	PosX     string `json:"pos_x"`
	PosY     string `json:"pos_y"`
	Rotation string `json:"rotation"`
	VelX     string `json:"vel_x"`
	VelY     string `json:"vel_y"`
	AngVel   string `json:"ang_vel"`
}

// cboxEvent is one contact or trigger event, in the order the old plugin sent them.
type cboxEvent struct {
	Tick        int    `json:"tick"`
	Kind        string `json:"kind"`
	Sensor      bool   `json:"sensor"`
	EntityA     uint32 `json:"entity_a"`
	EntityB     uint32 `json:"entity_b"`
	ShapeIndexA int    `json:"shape_index_a"`
	ShapeIndexB int    `json:"shape_index_b"`
}

type cboxHit struct {
	Entity     uint32 `json:"entity"`
	ShapeIndex int    `json:"shape_index"`
}

// cboxQuery is the result of one query. A ray and a sweep fill the hit fields; an overlap fills
// Hits, sorted by entity and shape.
type cboxQuery struct {
	Tick       int       `json:"tick"`
	Name       string    `json:"name"`
	Hit        bool      `json:"hit"`
	Entity     uint32    `json:"entity"`
	ShapeIndex int       `json:"shape_index"`
	PointX     string    `json:"point_x"`
	PointY     string    `json:"point_y"`
	NormalX    string    `json:"normal_x"`
	NormalY    string    `json:"normal_y"`
	Fraction   string    `json:"fraction"`
	Hits       []cboxHit `json:"hits"`
}

func readCBoxTrace(t *testing.T, scene string) cboxTrace {
	t.Helper()

	raw, err := os.ReadFile(filepath.Join("testdata", "cbox2d", scene+".json"))
	require.NoError(t, err, "the C reference of scene %s is missing; it cannot be regenerated", scene)

	var trace cboxTrace
	require.NoError(t, json.Unmarshal(raw, &trace))

	return trace
}

// cboxStartAngle is the angle a body really started from in the C build when its Transform2D
// said angle: the angle of the rotation Box2D's approximate MakeRot makes of it.
func cboxStartAngle(angle float64) float64 {
	rot := box2d.MakeRot(angle)

	return detmath.Atan2(rot.S, rot.C)
}

// cboxPair is a pair of collider slots, the lower entity first, as a signal of the module names
// it.
type cboxPair struct {
	a, b           cardinal.Entity
	shapeA, shapeB int
}

func compareCBoxPairs(x, y cboxPair) int {
	return cmp.Or(
		cmp.Compare(x.a, y.a), cmp.Compare(x.shapeA, y.shapeA),
		cmp.Compare(x.b, y.b), cmp.Compare(x.shapeB, y.shapeB),
	)
}

// cboxSignal is one contact signal reduced to what a fixture records of an event.
type cboxSignal struct {
	kind eventKind
	pair cboxPair
}

// cboxAnswers is what the three queries of queries_over_time returned.
type cboxAnswers struct {
	ray     physics.RaycastResult
	overlap []physics.OverlapHit
	sweep   physics.CircleSweepResult
}

// cboxAsk runs the three queries of queries_over_time, as the old scene ran them.
func cboxAsk(q physics.Query) cboxAnswers {
	return cboxAnswers{
		ray:     q.Raycast(physics.RaycastRequest{Origin: vec(-12, -3), End: vec(12, -3)}),
		overlap: q.OverlapAABB(physics.AABBOverlapRequest{Min: vec(-9, -4), Max: vec(-5, 4)}),
		sweep:   q.CircleSweep(physics.CircleSweepRequest{Start: vec(-12, 3), End: vec(12, 3), Radius: 0.4}),
	}
}

// cboxRun replays one scene against its fixture.
type cboxRun struct {
	t    *testing.T
	h    *worldHelper
	want cboxTrace
	// entity maps an entity id of the fixture to the entity of this run.
	entity map[uint32]cardinal.Entity
	// touching counts, per pair of collider slots, the Box2D contacts the fixture has begun and
	// not ended.
	touching map[cboxPair]int
	// Cursors into the fixture, the log of signals, and counts of what was compared.
	frame, event, query, seen int
	signals                   int
}

func newCBoxRun(t *testing.T, sc goldenScene) *cboxRun {
	t.Helper()

	r := &cboxRun{
		t:        t,
		h:        newWorld(t, sc.opts...),
		want:     readCBoxTrace(t, sc.name),
		entity:   map[uint32]cardinal.Entity{},
		touching: map[cboxPair]int{},
	}

	require.Equal(t, sc.name, r.want.Scenario)
	require.Equal(t, sc.steps, r.want.TickCount, "the scene runs as long as the fixture")
	require.NotEmpty(t, r.want.Frames)

	sc.spawn(r.h)

	for _, id := range r.h.spawned {
		if angle := r.h.rot(id); angle != 0 {
			r.h.setRot(id, cboxStartAngle(angle))
		}
	}

	// The fixture lists the bodies in entity order, which is spawn order there and here.
	first := r.want.Frames[0].Bodies
	require.Len(t, first, len(r.h.spawned), "the scene has the bodies of the fixture")

	for i, body := range first {
		require.Equal(t, body.Role, r.h.label(r.h.spawned[i]), "body %d of the fixture", i)

		r.entity[body.Entity] = r.h.spawned[i]
	}

	return r
}

func (r *cboxRun) number(text, where string) float64 {
	r.t.Helper()

	v, err := strconv.ParseFloat(text, 64)
	require.NoError(r.t, err, "%s: malformed number %q in the fixture", where, text)

	return v
}

func (r *cboxRun) near(want string, got float64, where string) {
	r.t.Helper()
	assert.InDelta(r.t, r.number(want, where), got, cboxDelta, where)
}

// nearAngle compares two angles around the circle, so that -pi and pi are the same angle.
func (r *cboxRun) nearAngle(want string, got float64, where string) {
	r.t.Helper()

	turn := math.Remainder(got-r.number(want, where), 2*math.Pi)
	assert.InDelta(r.t, 0, turn, cboxDelta, where)
}

// pairOf names the two collider slots of a fixture event as the module does: lower entity first.
func (r *cboxRun) pairOf(ev cboxEvent) cboxPair {
	r.t.Helper()

	a, okA := r.entity[ev.EntityA]
	b, okB := r.entity[ev.EntityB]
	require.True(r.t, okA && okB, "event at tick %d names an entity the fixture's frames do not", ev.Tick)

	pair := cboxPair{a: a, b: b, shapeA: ev.ShapeIndexA, shapeB: ev.ShapeIndexB}
	if b < a {
		pair = cboxPair{a: b, b: a, shapeA: ev.ShapeIndexB, shapeB: ev.ShapeIndexA}
	}

	return pair
}

// expectedSignals returns what the module must send in a tick for the fixture's events of that
// tick: a Begin when the first Box2D contact of a pair of collider slots begins, an End when the
// last one ends, the four kinds in the order the helper logs them and each kind in pair order.
func (r *cboxRun) expectedSignals(tick int) []cboxSignal {
	r.t.Helper()

	kinds := map[string]struct {
		kind  eventKind
		begin bool
	}{
		"contact_begin": {contactBegin, true},
		"contact_end":   {contactEnd, false},
		"trigger_begin": {triggerBegin, true},
		"trigger_end":   {triggerEnd, false},
	}

	out := []cboxSignal{}

	for ; r.event < len(r.want.Events) && r.want.Events[r.event].Tick == tick; r.event++ {
		ev := r.want.Events[r.event]

		kind, ok := kinds[ev.Kind]
		require.True(r.t, ok, "unknown event kind %q in the fixture", ev.Kind)
		require.Equal(r.t, kind.kind == triggerBegin || kind.kind == triggerEnd, ev.Sensor,
			"tick %d: the fixture marks trigger events as sensor events", tick)

		pair := r.pairOf(ev)

		if kind.begin {
			r.touching[pair]++
			if r.touching[pair] == 1 {
				out = append(out, cboxSignal{kind: kind.kind, pair: pair})
			}

			continue
		}

		r.touching[pair]--
		require.GreaterOrEqual(r.t, r.touching[pair], 0, "tick %d: the fixture ends a pair it never began", tick)

		if r.touching[pair] == 0 {
			out = append(out, cboxSignal{kind: kind.kind, pair: pair})
		}
	}

	slices.SortStableFunc(out, func(x, y cboxSignal) int {
		return cmp.Or(cmp.Compare(x.kind, y.kind), compareCBoxPairs(x.pair, y.pair))
	})

	return out
}

// checkSignals compares the signals of the tick that just ran with the fixture's events of it.
func (r *cboxRun) checkSignals(tick int) {
	r.t.Helper()

	got := []cboxSignal{}

	for _, e := range r.h.events[r.seen:] {
		p := e.payload
		got = append(got, cboxSignal{
			kind: e.kind,
			pair: cboxPair{a: p.EntityA, b: p.EntityB, shapeA: p.ShapeA, shapeB: p.ShapeB},
		})

		trigger := e.kind == triggerBegin || e.kind == triggerEnd
		assert.Equal(r.t, trigger, p.SensorA || p.SensorB, "tick %d: a trigger is a pair with a sensor in it", tick)
	}

	r.seen = len(r.h.events)
	r.signals += len(got)

	assert.Equal(r.t, r.expectedSignals(tick), got, "tick %d: contact and trigger signals against the C build's", tick)
}

// checkFrame compares every body with the fixture's next frame.
func (r *cboxRun) checkFrame(tick int) {
	r.t.Helper()

	require.Less(r.t, r.frame, len(r.want.Frames), "tick %d: the fixture has no more frames", tick)

	frame := r.want.Frames[r.frame]
	r.frame++

	require.Equal(r.t, tick, frame.Tick, "the fixture samples the ticks this test samples")
	require.Len(r.t, frame.Bodies, len(r.h.spawned), "tick %d: every body of the scene is in the frame", tick)

	for i, want := range frame.Bodies {
		id := r.h.spawned[i]
		where := "tick " + strconv.Itoa(tick) + " " + want.Role
		tr, vel := r.h.transform(id), r.h.velocity(id)

		r.near(want.PosX, tr.Position.X, where+" pos_x")
		r.near(want.PosY, tr.Position.Y, where+" pos_y")
		r.nearAngle(want.Rotation, tr.Rotation, where+" rotation")
		r.near(want.VelX, vel.Linear.X, where+" vel_x")
		r.near(want.VelY, vel.Linear.Y, where+" vel_y")
		r.near(want.AngVel, vel.Angular, where+" ang_vel")
	}
}

func (r *cboxRun) checkCast(want cboxQuery, got physics.RaycastResult) {
	r.t.Helper()

	where := "query " + want.Name + " at tick " + strconv.Itoa(want.Tick)

	assert.Equal(r.t, want.Hit, got.Hit, "%s: hit", where)
	// A miss names no entity in the fixture and none here.
	assert.Equal(r.t, r.entity[want.Entity], got.Entity, "%s: entity", where)
	assert.Equal(r.t, want.ShapeIndex, got.Shape, "%s: shape", where)
	r.near(want.PointX, got.Point.X, where+" point_x")
	r.near(want.PointY, got.Point.Y, where+" point_y")
	r.near(want.NormalX, got.Normal.X, where+" normal_x")
	r.near(want.NormalY, got.Normal.Y, where+" normal_y")
	r.near(want.Fraction, got.Fraction, where+" fraction")
}

func (r *cboxRun) checkOverlap(want cboxQuery, got []physics.OverlapHit) {
	r.t.Helper()

	hits := make([]physics.OverlapHit, 0, len(want.Hits))
	for _, hit := range want.Hits {
		hits = append(hits, physics.OverlapHit{Entity: r.entity[hit.Entity], Shape: hit.ShapeIndex})
	}

	assert.Equal(r.t, want.Hit, len(got) > 0, "query %s at tick %d: hit", want.Name, want.Tick)
	assert.Equal(r.t, hits, got, "query %s at tick %d: the shapes found, in order", want.Name, want.Tick)
}

// checkQueries runs the scene's queries, if the fixture has any for the tick, and compares them.
func (r *cboxRun) checkQueries(tick int) {
	r.t.Helper()

	if r.query >= len(r.want.Queries) || r.want.Queries[r.query].Tick != tick {
		return
	}

	got := queryBoth(r.h, cboxAsk)

	for ; r.query < len(r.want.Queries) && r.want.Queries[r.query].Tick == tick; r.query++ {
		want := r.want.Queries[r.query]

		switch want.Name {
		case "ray_horizontal":
			r.checkCast(want, got.ray)
		case "overlap_left_box":
			r.checkOverlap(want, got.overlap)
		case "sweep_mover_lane":
			r.checkCast(want, physics.RaycastResult(got.sweep))
		default:
			require.Fail(r.t, "the fixture has a query this test does not run", want.Name)
		}
	}
}

// TestGoldenTraceAgainstCBox2D replays the six golden scenes and compares them with what the C
// build of Box2D computed: see the comment at the top of this file. It is the old plugin's
// TestGoldenTrace; the module's own golden files are compared by the TestGoldenTrace of
// golden_trace_test.go.
func TestGoldenTraceAgainstCBox2D(t *testing.T) {
	t.Parallel()

	// What each fixture holds, so that a file cut short does not pass by having nothing in it.
	sizes := map[string]struct{ frames, events, queries int }{
		"falling_circles_floor": {31, 35, 0},
		"box_stack":             {31, 5, 0},
		"capsule_chain_ground":  {31, 18, 0},
		"sensor_trigger":        {21, 5, 0},
		"filter_matrix":         {21, 1, 0},
		"queries_over_time":     {16, 0, 45},
	}

	for _, sc := range goldenScenes() {
		t.Run(sc.name, func(t *testing.T) {
			t.Parallel()

			r := newCBoxRun(t, sc)

			size, ok := sizes[sc.name]
			require.True(t, ok, "a golden scene with no C reference")
			require.Len(t, r.want.Frames, size.frames)
			require.Len(t, r.want.Events, size.events)
			require.Len(t, r.want.Queries, size.queries)

			for tick := range sc.steps {
				r.h.tick()
				r.checkSignals(tick)

				if tick%cboxSampleEvery == 0 || tick == sc.steps-1 {
					r.checkFrame(tick)
				}

				r.checkQueries(tick)
			}

			assert.Equal(t, len(r.want.Frames), r.frame, "every frame of the fixture was compared")
			assert.Equal(t, len(r.want.Events), r.event, "every event of the fixture was accounted for")
			assert.Equal(t, len(r.want.Queries), r.query, "every query of the fixture was compared")

			// One begin of capsule_chain_ground is the second segment of the chain under a capsule
			// that is already touching it: the only event of the six fixtures the module does not
			// send.
			merged := 0
			if sc.name == "capsule_chain_ground" {
				merged = 1
			}

			assert.Equal(t, len(r.want.Events)-merged, r.signals, "signals sent against events recorded")
		})
	}
}
