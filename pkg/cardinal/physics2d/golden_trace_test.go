package physics2d_test

// Golden traces.
//
// Each scene below is run tick by tick and its trace (see helpers_golden_test.go: tick number,
// state digest and observation hash, one line per tick) is compared with a file checked in under
// testdata/golden/. The files are the reference for what the module computes on plain amd64: the
// same text must come out there for every worker count. arm64 and GOAMD64=v3 give other bits,
// because rotations go through package math. A difference in the last bit of any body, contact
// point or query result changes a line.
//
// Every scene has two files. <scene>.txt is the scene left alone. <scene>_rebuilt.txt is the same
// scene with the Box2D world dropped after every goldenRebuildEvery physics ticks, always right
// before a physics tick, so that the tick that follows rebuilds the world from the tables and
// steps it. A rebuilt world is not the world it replaces, so the two files differ from the first
// rebuild on; each must be reproduced exactly.
//
// Regenerate the files, on plain amd64, with:
//
//	PHYSICS2D_UPDATE_GOLDEN=1 go test -count=1 -run '^TestGoldenTrace$' ./pkg/cardinal/physics2d/
//
// and then compare all three targets with them, without the variable (the arm64 binary needs an
// arm64 machine or qemu-aarch64 registered with binfmt_misc):
//
//	go test -count=1 -run 'TestGolden' ./pkg/cardinal/physics2d/
//	GOAMD64=v3 go test -count=1 -run 'TestGolden' ./pkg/cardinal/physics2d/
//	GOARCH=arm64 go test -count=1 -timeout 20m -run 'TestGolden' ./pkg/cardinal/physics2d/
//
// Regenerate only for a change that is meant to change what the module computes or what a scene
// observes, never to make a failure go away: a trace that differs between two architectures is a
// determinism bug.
//
// The scenes are the ones the old plugin's golden test ran, field for field. Its fixtures were
// JSON of sampled positions recorded from the C build of Box2D in float32; the module computes in
// float64 and converts angles exactly, so none of their bits can be expected here. What is kept
// of them here is where every body ended up: goldenScene.oldFinal, compared to goldenOldDelta.
// One scene has none, for the reason given there. The fixtures themselves are in testdata/cbox2d,
// and golden_cbox2d_test.go compares the scenes with all of them, tick by tick, to the plugin's
// tolerance: every sampled pose and velocity, every contact event and every query.

import (
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	physics "github.com/argus-labs/world-engine/pkg/cardinal/physics2d"
)

const (
	// goldenUpdateEnv, set to "1", makes TestGoldenTrace and TestMatrixSceneGolden write the
	// golden files instead of comparing with them.
	goldenUpdateEnv = "PHYSICS2D_UPDATE_GOLDEN"
	// goldenRegenerate writes every golden file of the package, on plain amd64.
	goldenRegenerate = goldenUpdateEnv +
		"=1 go test -count=1 -run '^(TestGoldenTrace|TestMatrixSceneGolden)$' ./pkg/cardinal/physics2d/"
	// goldenSampleEvery is how often, in physics ticks, a scene with queries runs them.
	goldenSampleEvery = 10
	// goldenRebuildEvery is how often, in physics ticks, a rebuilt variant drops the Box2D world.
	goldenRebuildEvery = 20
	// goldenWorkers is the worker count TestGoldenTraceWorkers runs the scenes with.
	goldenWorkers = 4
	// goldenOldDelta is how far, in metres, a body may end from where the old plugin left it.
	goldenOldDelta = 1e-2
	// goldenFilterBits is the category and mask the old scenes gave every shape they did not
	// filter.
	goldenFilterBits = 0xFFFF
)

// goldenFinal is where the old plugin left one body at the end of a scene.
type goldenFinal struct {
	label string
	x, y  float64
}

// goldenScene is one recorded simulation.
type goldenScene struct {
	name string
	// steps is the number of physics ticks.
	steps int
	opts  []worldOption
	// spawn creates the scene's bodies.
	spawn func(h *worldHelper)
	// sample, if set, runs the scene's queries. It is given a query tick of its own after the
	// first physics tick and after every goldenSampleEvery-th from there.
	sample func(q physics.Query, obs *goldenObs)
	// oldFinal lists the scene's bodies in spawn order with the position the old plugin's golden
	// trace ends on. It is nil for a scene the old plugin did not simulate as written.
	oldFinal []goldenFinal
}

// goldenCase is one golden file: a scene, left alone or rebuilt.
type goldenCase struct {
	name    string
	scene   goldenScene
	rebuilt bool
}

func goldenCases() []goldenCase {
	var cases []goldenCase

	for _, sc := range goldenScenes() {
		cases = append(cases,
			goldenCase{name: sc.name, scene: sc},
			goldenCase{name: sc.name + "_rebuilt", scene: sc, rebuilt: true},
		)
	}

	return cases
}

// runGoldenScene runs one scene and returns the world it ran in and its trace.
func runGoldenScene(t *testing.T, c goldenCase, workers int) (*worldHelper, []string) {
	t.Helper()

	sc := c.scene
	h := newWorld(t, slices.Concat(sc.opts, []worldOption{withWorkers(workers)})...)
	sc.spawn(h)

	tr := newGoldenTrace(h)

	for step := range sc.steps {
		if c.rebuilt && step > 0 && step%goldenRebuildEvery == 0 {
			h.invalidate()
		}

		tr.step()

		if sc.sample != nil && step%goldenSampleEvery == 0 {
			tr.query(sc.sample)
		}
	}

	return h, tr.lines
}

func goldenPath(name string) string {
	return filepath.Join("testdata", "golden", name+".txt")
}

func writeGolden(t *testing.T, name string, lines []string) {
	t.Helper()

	path := goldenPath(name)
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o750))

	blob := strings.Join(lines, "\n") + "\n"
	require.NoError(t, os.WriteFile(path, []byte(blob), 0o600))
	t.Logf("wrote %s: %d lines, %d bytes", path, len(lines), len(blob))
}

func readGolden(t *testing.T, name string) []string {
	t.Helper()

	path := goldenPath(name)
	raw, err := os.ReadFile(path)
	require.NoError(t, err, "no golden file %s; write it with:\n    %s", path, goldenRegenerate)

	return strings.Split(strings.TrimSuffix(string(raw), "\n"), "\n")
}

// assertOldFinals checks that a scene left every body where the old plugin's golden trace left
// it, to goldenOldDelta. It is a check of physics, not of bits: it catches a scene that was ported
// wrong and a module that simulates something else, which a regenerated golden file would not.
func assertOldFinals(t *testing.T, sc goldenScene, h *worldHelper) {
	t.Helper()

	require.Len(t, h.spawned, len(sc.oldFinal), "one old final position for every body of the scene")

	for i, want := range sc.oldFinal {
		id := h.spawned[i]
		require.Equal(t, want.label, h.label(id), "the old final positions are listed in spawn order")

		got := h.pos(id)
		assert.InDelta(t, want.x, got.X, goldenOldDelta, "%s: final x against the old plugin's", want.label)
		assert.InDelta(t, want.y, got.Y, goldenOldDelta, "%s: final y against the old plugin's", want.label)
	}
}

// TestGoldenTrace compares the trace of every scene, left alone and rebuilt, with its golden file,
// or writes the files when goldenUpdateEnv is set. Writing stays serial, so that the files are
// complete before any parallel test reads them.
func TestGoldenTrace(t *testing.T) {
	skipUnlessGoldenBuild(t)

	update := os.Getenv(goldenUpdateEnv) == "1"
	if !update {
		t.Parallel()
	}

	for _, c := range goldenCases() {
		t.Run(c.name, func(t *testing.T) {
			if !update {
				t.Parallel()
			}

			h, got := runGoldenScene(t, c, 0)

			// The old plugin never dropped its world mid-scene: only the scene left alone is the
			// scene it ran.
			if !c.rebuilt && c.scene.oldFinal != nil {
				assertOldFinals(t, c.scene, h)
			}

			if update {
				writeGolden(t, c.name, got)
				return
			}

			requireSameTrace(t, readGolden(t, c.name), got, "golden trace "+goldenPath(c.name),
				"If the module or the scene was meant to change, regenerate on plain amd64 and rerun on "+
					"the other architectures:\n    "+goldenRegenerate)
		})
	}
}

// TestGoldenTraceWorkers runs every scene with a parallel Box2D step and requires the trace of the
// serial run, the golden file: Config.Workers may change how long a step takes and nothing else.
// It never writes the files.
func TestGoldenTraceWorkers(t *testing.T) {
	skipUnlessGoldenBuild(t)
	t.Parallel()

	for _, c := range goldenCases() {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()

			_, got := runGoldenScene(t, c, goldenWorkers)

			requireSameTrace(t, readGolden(t, c.name), got,
				"trace with "+strconv.Itoa(goldenWorkers)+" workers against golden trace "+goldenPath(c.name),
				"TestGoldenTrace compares the serial run with the same file: if it passes, the worker "+
					"count changed the trace.")
		})
	}
}

// -----------------------------------------------------------------------------
// Scenes
// -----------------------------------------------------------------------------

func goldenScenes() []goldenScene {
	return []goldenScene{
		goldenFallingCirclesFloor(),
		goldenBoxStack(),
		goldenCapsuleChainGround(),
		goldenSensorTrigger(),
		goldenFilterMatrix(),
		goldenQueriesOverTime(),
	}
}

// goldenMat gives a shape the material and the filter of an old golden scene. The old scenes were
// struct literals, in which a field not named is zero; the shape builders of helpers_test.go
// default to density 1, friction 0.3 and every filter bit.
func goldenMat(s physics.ColliderShape, density, friction, restitution float64) physics.ColliderShape {
	s.Density = density
	s.Friction = friction
	s.Restitution = restitution

	return withFilter(s, goldenFilterBits, goldenFilterBits, 0)
}

// skipUnlessGoldenBuild skips a golden test on any build but plain amd64, where the files are
// recorded. A journal only replays on the build that recorded it, and rotations go through package
// math, which gives other bits on arm64 and at GOAMD64=v3.
func skipUnlessGoldenBuild(t *testing.T) {
	t.Helper()

	if !goldenBuild {
		t.Skip("the golden files are recorded on plain amd64; this build rounds package math differently")
	}
}

// goldenAt returns base + step*i, rounded after the multiplication and again after the addition
// on every architecture. Written inline, the two may be fused into one operation that rounds once
// where the CPU has one (arm64, GOAMD64=v3), which can give another last bit: a scene would then
// start from a different state there, and its trace would differ for a reason that has nothing to
// do with the module.
func goldenAt(base, step float64, i int) float64 {
	return base + float64(step*float64(i))
}

// (a) Eight dynamic circles with varied radii and restitution dropped onto a static box floor.
func goldenFallingCirclesFloor() goldenScene {
	return goldenScene{
		name:  "falling_circles_floor",
		steps: 300,
		spawn: func(h *worldHelper) {
			h.spawn("floor", 0, 0, body(physics.BodyTypeStatic, goldenMat(box(20, 0.5), 0, 0.4, 0)))

			for i := range 8 {
				h.spawn("circle_"+strconv.Itoa(i), goldenAt(-7, 2, i), goldenAt(5, 0.5, i),
					body(physics.BodyTypeDynamic,
						goldenMat(circle(goldenAt(0.2, 0.05, i)), 1, 0.3, goldenAt(0, 0.1, i))))
			}
		},
		oldFinal: []goldenFinal{
			{"floor", 0, 0},
			{"circle_0", -7, 0.69992870092391968},
			{"circle_1", -5, 0.74992972612380981},
			{"circle_2", -3, 0.79992973804473877},
			{"circle_3", -1, 0.84992974996566772},
			{"circle_4", 1, 0.8999297022819519},
			{"circle_5", 3, 0.94992971420288086},
			{"circle_6", 5, 0.99992966651916504},
			{"circle_7", 7, 1.0305335521697998},
		},
	}
}

// (b) Five dynamic boxes stacked with a small lateral offset, settling onto a static floor.
func goldenBoxStack() goldenScene {
	return goldenScene{
		name:  "box_stack",
		steps: 300,
		spawn: func(h *worldHelper) {
			h.spawn("floor", 0, 0, body(physics.BodyTypeStatic, goldenMat(box(10, 0.5), 0, 0.6, 0)))

			for i := range 5 {
				// A small alternating X offset, so that the stack has to settle and does not start
				// in a perfectly symmetric pose.
				h.spawn("box_"+strconv.Itoa(i), goldenAt(0, 0.03, i)*float64(1-2*(i%2)), goldenAt(1.05, 1.05, i),
					body(physics.BodyTypeDynamic, goldenMat(box(0.5, 0.5), 1, 0.6, 0)))
			}
		},
		oldFinal: []goldenFinal{
			{"floor", 0, 0},
			{"box_0", -1.727195740386378e-05, 0.99956327676773071},
			{"box_1", -0.025717563927173615, 1.9968501329421997},
			{"box_2", 0.063515633344650269, 2.9948828220367432},
			{"box_3", -0.089342750608921051, 3.9932754039764404},
			{"box_4", 0.12188329547643661, 4.9923791885375977},
		},
	}
}

// (c) Four dynamic capsules and two dynamic convex polygons falling onto a static chain terrain.
func goldenCapsuleChainGround() goldenScene {
	return goldenScene{
		name:  "capsule_chain_ground",
		steps: 300,
		spawn: func(h *worldHelper) {
			// A chain is one-sided: winding it right to left makes its normals face up, so bodies
			// land on top of it.
			h.spawn("terrain", 0, 0, body(physics.BodyTypeStatic, goldenMat(
				chain(vec(14, 1), vec(7, -1), vec(0, -2), vec(-7, -1), vec(-14, 1)), 0, 0.5, 0)))

			for i := range 4 {
				h.spawn("capsule_"+strconv.Itoa(i), goldenAt(-6, 4, i), goldenAt(6, 0.7, i),
					body(physics.BodyTypeDynamic, goldenMat(capsule(vec(0, -0.4), vec(0, 0.4), 0.25), 1, 0.4, 0.05)))
			}

			for i := range 2 {
				h.spawnFull("poly_"+strconv.Itoa(i),
					physics.Transform2D{
						Position: vec(goldenAt(-4, 8, i), goldenAt(10, 1, i)),
						Rotation: goldenAt(0.2, 0.3, i),
					},
					physics.Velocity2D{},
					body(physics.BodyTypeDynamic, goldenMat(
						polygon(vec(-0.5, -0.4), vec(0.5, -0.4), vec(0.35, 0.5), vec(-0.35, 0.5)), 1, 0.4, 0)))
			}
		},
		// No oldFinal: the old plugin did not run this scene as it is written. It made a body's
		// rotation with Box2D's approximate MakeRot, which turned the polygons' 0.2 and 0.5 rad
		// into 0.20165 and 0.50067; the module converts exactly. The polygons tumble into the
		// capsules, and the 1.6e-3 rad at the start is 1.011e-2 m at the end (poly_0), just past
		// goldenOldDelta. Started at the old plugin's two angles, the module ends within 3.7e-4 m
		// of where the old plugin did.
	}
}

// (d) A dynamic circle falls through a static sensor box and lands on a solid floor: a trigger
// begins and ends around the sensor, and a contact begins on the floor.
func goldenSensorTrigger() goldenScene {
	return goldenScene{
		name:  "sensor_trigger",
		steps: 200,
		spawn: func(h *worldHelper) {
			h.spawn("floor", 0, 0, body(physics.BodyTypeStatic, goldenMat(box(8, 0.5), 0, 0.3, 0)))
			h.spawn("sensor_gate", 0, 5, body(physics.BodyTypeStatic, asSensor(goldenMat(box(2, 0.5), 0, 0, 0))))
			h.spawn("faller", 0, 10, body(physics.BodyTypeDynamic, goldenMat(circle(0.3), 1, 0.3, 0.2)))
		},
		oldFinal: []goldenFinal{
			{"floor", 0, 0},
			{"sensor_gate", 0, 5},
			{"faller", 0, 0.79992973804473877},
		},
	}
}

// (e) Three category, mask and group combinations that collide selectively:
//   - lane A (x = -10): matching category and mask, the ball rests on its floor;
//   - lane B (x = 0): disjoint category and mask, the ball falls through its floor;
//   - lane C (x = 10): matching category and mask but a shared negative group, which overrides
//     them and never collides, so the ball falls through.
func goldenFilterMatrix() goldenScene {
	const (
		catA = 0x0001
		catB = 0x0002
		catC = 0x0004
		catX = 0x0008 // a category nothing masks against
	)

	floor := func(h *worldHelper, label string, x float64, category, mask uint64, group int32) {
		h.spawn(label, x, 0, body(physics.BodyTypeStatic,
			withFilter(goldenMat(box(3, 0.5), 0, 0.3, 0), category, mask, group)))
	}
	ball := func(h *worldHelper, label string, x float64, category, mask uint64, group int32) {
		h.spawn(label, x, 5, body(physics.BodyTypeDynamic,
			withFilter(goldenMat(circle(0.4), 1, 0.3, 0), category, mask, group)))
	}

	return goldenScene{
		name:  "filter_matrix",
		steps: 200,
		spawn: func(h *worldHelper) {
			floor(h, "floor_match", -10, catA, catA, 0)
			ball(h, "ball_match", -10, catA, catA, 0)
			floor(h, "floor_disjoint", 0, catB, catB, 0)
			ball(h, "ball_disjoint", 0, catX, catX, 0)
			floor(h, "floor_group", 10, catC, catC, -7)
			ball(h, "ball_group", 10, catC, catC, -7)
		},
		oldFinal: []goldenFinal{
			{"floor_match", -10, 0},
			{"ball_match", -10, 0.89992868900299072},
			{"floor_disjoint", 0, 0},
			{"ball_disjoint", 0, -50.624874114990234},
			{"floor_group", 10, 0},
			{"ball_group", 10, -50.624874114990234},
		},
	}
}

// (f) Static geometry, a kinematic mover and a drifting dynamic ball, with a raycast, an AABB
// overlap and a circle sweep run every goldenSampleEvery physics ticks. There is no gravity, so
// the motion is analytic and the query results sweep across the scene predictably.
func goldenQueriesOverTime() goldenScene {
	return goldenScene{
		name:  "queries_over_time",
		steps: 150,
		opts:  []worldOption{withZeroGravity()},
		spawn: func(h *worldHelper) {
			h.spawn("wall", 5, 0, body(physics.BodyTypeStatic, goldenMat(box(0.5, 2), 0, 0, 0)))
			h.spawn("pillar", -6, 0, body(physics.BodyTypeStatic, goldenMat(circle(0.75), 0, 0, 0)))

			mover := body(physics.BodyTypeKinematic, goldenMat(box(0.5, 0.5), 0, 0, 0))
			mover.GravityScale = 0
			h.spawnMoving("mover", -8, 3, 2, 0, mover)

			h.spawnFull("drifter",
				physics.Transform2D{Position: vec(-8, -3)},
				physics.Velocity2D{Linear: vec(1.5, 0), Angular: 0.5},
				zeroG(goldenMat(circle(0.35), 1, 0, 0)))
		},
		sample: func(q physics.Query, obs *goldenObs) {
			// A ray along the drifter's lane: only the drifter sits at y = -3, so the hit fraction
			// follows its motion.
			obs.raycast(q.Raycast(physics.RaycastRequest{Origin: vec(-12, -3), End: vec(12, -3)}))
			// A box narrow enough that the mover and then the drifter leave it mid-run, so the
			// set of hits shrinks over time.
			obs.overlap(q.OverlapAABB(physics.AABBOverlapRequest{Min: vec(-9, -4), Max: vec(-5, 4)}))
			obs.sweep(q.CircleSweep(physics.CircleSweepRequest{Start: vec(-12, 3), End: vec(12, 3), Radius: 0.4}))
		},
		oldFinal: []goldenFinal{
			{"wall", 5, 0},
			{"pillar", -6, 0},
			{"mover", -3.000004768371582, 3},
			{"drifter", -4.2499856948852539, -3},
		},
	}
}
