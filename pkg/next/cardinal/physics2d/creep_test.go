package physics2d_test

import (
	"math"
	"testing"

	"github.com/argus-labs/world-engine/pkg/next/cardinal"
	physics "github.com/argus-labs/world-engine/pkg/next/cardinal/physics2d"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The creep probe measures what a rebuild does to bodies at rest. A rebuilt Box2D world has none
// of the old one's solver state. A pile that is asleep is left asleep and must not move at all.
// A pile that is awake when the world is dropped settles again from a cold start, and moves a
// little each time. The package comment quotes the numbers this test logs, and the test fails if
// they stop being true.

const (
	creepStack   cardinal.Identity = "p:stack"
	creepPyramid cardinal.Identity = "p:pyramid"
	creepSlope   cardinal.Identity = "p:slope"
	creepBall    cardinal.Identity = "p:ball"
)

func creepGroups() []cardinal.Identity {
	return []cardinal.Identity{creepStack, creepPyramid, creepSlope, creepBall}
}

// buildCreepScene is a scene with nothing in it but things at rest: four stacks of ten boxes, a
// pyramid eight boxes wide, balls on the ground, and boxes held by friction on a 15 degree ramp.
// With sleep false no body in it ever falls asleep.
func buildCreepScene(t testing.TB, s *cardinal.Shard, sleep bool) {
	t.Helper()

	resting := func(shape physics.ColliderShape) physics.PhysicsBody2D {
		pb := body(physics.BodyTypeDynamic, shape)
		pb.SleepingAllowed = sleep

		return pb
	}

	matrixSpawn(t, s, matrixWorld, vec(0, -0.5), vec(0, 0), body(physics.BodyTypeStatic, box(60, 0.5)))

	for _, x := range []float64{-20, -14, 14, 20} {
		for level := range 10 {
			matrixSpawn(t, s, creepStack, vec(x, 0.5+float64(level)), vec(0, 0), resting(box(0.5, 0.5)))
		}
	}

	const base = 8
	for row := range base {
		for col := range base - row {
			x := (float64(col) - float64(base-row-1)/2) * 1.05
			matrixSpawn(t, s, creepPyramid, vec(x, 0.5+float64(row)), vec(0, 0), resting(box(0.5, 0.5)))
		}
	}

	for i := range 6 {
		matrixSpawn(t, s, creepBall, vec(30+2*float64(i), 0.4), vec(0, 0), resting(circle(0.4)))
	}

	const tilt = 15 * math.Pi / 180

	_, err := s.Spawn(matrixWorld,
		physics.Transform2D{Position: vec(-40, 3), Rotation: tilt},
		physics.Velocity2D{},
		body(physics.BodyTypeStatic, withFriction(box(8, 0.5), 0.9)))
	require.NoError(t, err)

	sin, cos := math.Sincos(tilt)

	for i := range 4 {
		along := -5 + 3*float64(i)
		// One box-height above the ramp's top face, measured along its normal.
		at := vec(-40+along*cos-1.0*sin, 3+along*sin+1.0*cos)
		_, err := s.Spawn(creepSlope,
			physics.Transform2D{Position: at, Rotation: tilt},
			physics.Velocity2D{},
			resting(withFriction(box(0.5, 0.5), 0.9)))
		require.NoError(t, err)
	}
}

type creepPose map[cardinal.Entity]physics.Vec2

func creepPoses(s *cardinal.Shard) (creepPose, int) {
	poses := make(creepPose)
	awake := 0

	for _, owner := range creepGroups() {
		for e := range s.OwnedBy(owner) {
			tr, _ := cardinal.Get[physics.Transform2D](s, e)
			poses[e] = tr.Position

			if pb, _ := cardinal.Get[physics.PhysicsBody2D](s, e); pb.Awake {
				awake++
			}
		}
	}

	return poses, awake
}

func creepDistance(a, b physics.Vec2) float64 { return math.Hypot(a.X-b.X, a.Y-b.Y) }

type creepResult struct {
	perInterval float64 // the furthest any body ended up from where it was an interval earlier
	mean        float64 // the mean of that over every body and interval
	jiggle      float64 // the furthest any body was from that place at any tick of an interval
	total       float64 // the furthest any body ended up from where it was when measuring began
	bodies      int
}

type creepRun struct {
	hz        int
	sleep     bool // whether the bodies may fall asleep
	rebuild   bool // whether the world is dropped at the start of every interval
	intervals int
	ticks     int // ticks in an interval
}

// measureCreep lets the scene come to rest, then runs it for a number of intervals and reports
// how far each group of bodies moved, by interval and in all. It also returns the most bodies it
// saw awake after the scene had come to rest.
func measureCreep(t *testing.T, run creepRun) (map[cardinal.Identity]creepResult, int) {
	t.Helper()

	s, err := cardinal.NewShard(cardinal.ShardOptions{TickRate: run.hz},
		physics.Module(physics.Config{Gravity: vec(0, -10)}))
	require.NoError(t, err)
	buildCreepScene(t, s, run.sleep)

	tick := func() {
		_, err := s.Tick(cardinal.TickInput{})
		require.NoError(t, err)
	}

	// Come to rest: asleep if the bodies may sleep, and thirty seconds on if they may not.
	for range 30 * run.hz {
		tick()

		if _, awake := creepPoses(s); run.sleep && awake == 0 {
			break
		}
	}

	first, awake := creepPoses(s)
	require.Equal(t, run.sleep, awake == 0, "the scene did not come to rest as asked")

	results := make(map[cardinal.Identity]creepResult)
	sums := make(map[cardinal.Identity]float64)
	mostAwake := 0

	for range run.intervals {
		before, _ := creepPoses(s)

		if run.rebuild {
			s.InvalidateResources()
		}

		for range run.ticks {
			tick()

			now, nowAwake := creepPoses(s)
			mostAwake = max(mostAwake, nowAwake)

			for _, owner := range creepGroups() {
				r := results[owner]
				for e := range s.OwnedBy(owner) {
					r.jiggle = max(r.jiggle, creepDistance(now[e], before[e]))
				}

				results[owner] = r
			}
		}

		after, _ := creepPoses(s)

		for _, owner := range creepGroups() {
			r := results[owner]
			r.bodies = 0

			for e := range s.OwnedBy(owner) {
				d := creepDistance(after[e], before[e])
				r.perInterval = max(r.perInterval, d)
				r.total = max(r.total, creepDistance(after[e], first[e]))
				sums[owner] += d
				r.bodies++
			}

			results[owner] = r
		}
	}

	for _, owner := range creepGroups() {
		r := results[owner]
		r.mean = sums[owner] / float64(r.bodies*run.intervals)
		results[owner] = r
	}

	return results, mostAwake
}

func creepRates() map[int]string { return map[int]string{60: "60Hz", 20: "20Hz"} }

// TestRebuildLeavesSleepersWhereTheyAre is the reason sleepers are left asleep: stacks, a pyramid
// and boxes on a ramp, all asleep, go through forty rebuilds without one of them waking or moving
// by one bit. (Woken by every rebuild instead, the pyramid spread 26 mm in forty rebuilds at 60 Hz
// and the stacks of ten fell over at 20 Hz.)
func TestRebuildLeavesSleepersWhereTheyAre(t *testing.T) {
	t.Parallel()

	for hz, name := range creepRates() {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			results, awake := measureCreep(t, creepRun{hz: hz, sleep: true, rebuild: true, intervals: 40, ticks: 30})
			assert.Zero(t, awake, "no body woke")

			for _, owner := range creepGroups() {
				r := results[owner]
				assert.Positive(t, r.bodies)
				assert.Zero(t, r.jiggle, "%s moved during an interval", owner)
				assert.Zero(t, r.total, "%s moved", owner)
			}
		})
	}
}

// TestRebuildCreepOfAwakePiles measures the cost that remains: a pile that is awake when the
// world is dropped. Its bodies are not allowed to sleep here, so every rebuild cold-starts all of
// them; the same scene never rebuilt is the control. The bounds are the rates the package comment
// gives.
//
// At 60 Hz the pile takes twenty rebuilds in a row. At 20 Hz one is measured: a stack of ten that
// is never allowed to sleep falls over within about five (set PHYSICS2D_CREEP_REBUILDS to see it).
func TestRebuildCreepOfAwakePiles(t *testing.T) {
	t.Parallel()

	// Rebuilds in a row, then the most a body may move over one of them and over all, in metres.
	limits := map[int][3]float64{60: {20, 0.005, 0.03}, 20: {1, 0.03, 0.03}}

	for hz, name := range creepRates() {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			intervals := envInt("PHYSICS2D_CREEP_REBUILDS", int(limits[hz][0]))
			ticks := envInt("PHYSICS2D_CREEP_INTERVAL", 120)

			kept, _ := measureCreep(t, creepRun{hz: hz, intervals: intervals, ticks: ticks})
			rebuilt, _ := measureCreep(t, creepRun{hz: hz, rebuild: true, intervals: intervals, ticks: ticks})

			for _, owner := range creepGroups() {
				k, r := kept[owner], rebuilt[owner]
				t.Logf("%-10s %2d bodies, %d intervals of %d ticks: per rebuild max %.4f mm mean %.5f mm, "+
					"jiggle %.3f mm, in all %.3f mm (never rebuilt: per interval max %.4f mm, in all %.3f mm)",
					owner, r.bodies, intervals, ticks, r.perInterval*1000, r.mean*1000, r.jiggle*1000, r.total*1000,
					k.perInterval*1000, k.total*1000)

				if intervals != int(limits[hz][0]) {
					continue // a run asked for by hand: logged, not judged
				}

				assert.Less(t, r.perInterval, limits[hz][1], "%s: creep over one rebuild", owner)
				assert.Less(t, r.total, limits[hz][2], "%s: creep over %d rebuilds", owner, intervals)
			}
		})
	}
}
