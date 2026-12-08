package physics2d_test

import (
	"fmt"
	"math"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/pkg/next/cardinal"
	physics "github.com/argus-labs/world-engine/pkg/next/cardinal/physics2d"
)

const (
	determinismSteps = 180
	// determinismSampleEvery is how often, in physics ticks, the scene's queries run.
	determinismSampleEvery = 10
	// determinismMutateAt and determinismRebuildAt are the physics ticks after which the scene is
	// edited and the Box2D world is dropped.
	determinismMutateAt  = 60
	determinismRebuildAt = 120
)

// determinismScene is the scene of TestDigestIsWorkerInvariant in one world, and the bodies its
// run goes on to edit.
type determinismScene struct {
	h           *worldHelper
	manuals     []cardinal.Entity
	doomed      []cardinal.Entity
	resizeables []cardinal.Entity
}

func newDeterminismScene(t *testing.T, workers int) *determinismScene {
	t.Helper()

	sc := &determinismScene{}
	sc.h = newWorld(t, withWorkers(workers), withInit(sc.spawn))

	return sc
}

func (sc *determinismScene) spawn(h *worldHelper) {
	// Static terrain: wide floor, open chain valley, edge ramp, closed loop.
	h.spawn("floor", 0, groundY, ground(120))
	h.spawn("chain-valley", 0, 12, body(physics.BodyTypeStatic,
		chain(vec(24, 3), vec(12, 0), vec(0, -1), vec(-12, 0), vec(-24, 3))))
	h.spawn("edge-ramp", -40, 8, body(physics.BodyTypeStatic, edge(vec(-6, 2), vec(6, -1))))
	h.spawn("loop-bin", 45, 6, body(physics.BodyTypeStatic,
		chainLoop(vec(-5, -4), vec(-5, 4), vec(5, 4), vec(5, -4))))

	// 4 stacks of 8 boxes (32 dynamic bodies), for dense constraint graphs in several islands.
	for s := range 4 {
		baseX := -60.0 + float64(s)*8.0

		for i := range 8 {
			y := 0.5 + float64(i)*1.02
			x := baseX + 0.02*float64(i%2)
			h.spawn(fmt.Sprintf("stack-%d-%d", s, i), x, y,
				body(physics.BodyTypeDynamic, withFriction(box(0.5, 0.5), 0.6)))
		}
	}

	// 80 mixed dynamic shapes raining onto the floor and the chain valley.
	for i := range 80 {
		x := -32.0 + float64(i%16)*4.0
		y := 18.0 + float64(i/16)*3.0

		var sh physics.ColliderShape

		switch i % 4 {
		case 0:
			sh = withRestitution(circle(0.35+0.05*float64(i%3)), 0.15*float64(i%4))
		case 1:
			sh = withFriction(box(0.4, 0.4), 0.2+0.15*float64(i%4))
		case 2:
			sh = polygon(vec(-0.4, -0.3), vec(0.4, -0.3), vec(0.25, 0.45), vec(-0.25, 0.45))
		default:
			sh = capsule(vec(-0.3, 0), vec(0.3, 0), 0.22)
		}

		pb := body(physics.BodyTypeDynamic, sh)
		pb.LinearDamping = 0.05 * float64(i%3)
		pb.Bullet = i%7 == 0
		id := h.spawnMoving(fmt.Sprintf("rain-%02d", i), x, y, float64(i%5-2)*0.5, 0, pb)

		if i < 6 {
			sc.doomed = append(sc.doomed, id)
		} else if i < 12 {
			sc.resizeables = append(sc.resizeables, id)
		}
	}

	// 16 compound bodies: a solid box, a rotated box and a sensor circle.
	for i := range 16 {
		x := -30.0 + float64(i)*4.0
		h.spawn(fmt.Sprintf("compound-%02d", i), x, 36.0+float64(i%3)*2.0,
			body(physics.BodyTypeDynamic,
				atOffset(box(0.35, 0.35), -0.5, 0),
				rotatedBy(atOffset(box(0.5, 0.15), 0.4, 0.3), math.Pi/6),
				asSensor(circle(0.9)),
			))
	}

	// 10 kinematic pushers and 10 dynamic targets, each pair on a pad of its own.
	for i := range 10 {
		y := 50.0 + float64(i)*3.0
		h.spawn(fmt.Sprintf("kpad-%02d", i), 0, y-1.5, body(physics.BodyTypeStatic, box(12, 0.5)))
		h.spawnMoving(fmt.Sprintf("kpush-%02d", i), -6, y, 2.5, 0,
			body(physics.BodyTypeKinematic, box(0.5, 0.5)))
		h.spawn(fmt.Sprintf("ktarget-%02d", i), 0, y,
			body(physics.BodyTypeDynamic, withFriction(box(0.5, 0.5), 0.2)))
	}

	// 8 manual bodies over 8 sensors in a row.
	for i := range 8 {
		x := 60.0 + float64(i)*4.0
		h.spawn(fmt.Sprintf("sensor-%02d", i), x, 4.0, body(physics.BodyTypeStatic, asSensor(circle(1.5))))
		sc.manuals = append(sc.manuals,
			h.spawn(fmt.Sprintf("manual-%02d", i), x, 8.0, body(physics.BodyTypeManual, box(0.4, 0.4))))
	}

	// 12 filtered pairs, with high category bits and signed group indexes.
	for i := range 12 {
		y := 90.0 + float64(i)*3.0
		cat := uint64(1) << (32 + i%16)
		group := int32(i%3 - 1)
		h.spawnMoving(fmt.Sprintf("filt-l-%02d", i), -4, y, 3, 0,
			zeroG(withFilter(box(0.4, 0.4), cat, cat, group)))
		h.spawnMoving(fmt.Sprintf("filt-r-%02d", i), 4, y, -3, 0,
			zeroG(withFilter(box(0.4, 0.4), cat, cat, group)))
	}
}

// mutate edits the scene mid-run: bodies are destroyed, reshaped in place and spawned.
func (sc *determinismScene) mutate() {
	for _, id := range sc.doomed {
		sc.h.destroy(id)
	}

	for _, id := range sc.resizeables {
		sc.h.editShape0(id, func(sh *physics.ColliderShape) {
			sh.Friction = 0.85
			sh.Density = 2.0
		})
	}

	sc.h.spawn("late-drop", 45, 8, body(physics.BodyTypeDynamic, circle(0.4)))
}

// sample asks the world three things whose answers move with the bodies: what a ray down the
// middle of the rain meets first, what lies in the chain valley, sensors included, and where a
// circle swept along the lowest pusher lane stops.
func (*determinismScene) sample(q physics.Query, obs *goldenObs) {
	obs.raycast(q.Raycast(physics.RaycastRequest{Origin: vec(0.1, 45), End: vec(0.1, -5)}))
	obs.overlap(q.OverlapAABB(physics.AABBOverlapRequest{
		Min:    vec(-12, 10),
		Max:    vec(12, 16),
		Filter: &physics.QueryFilter{CategoryBits: catAll, MaskBits: maskAll, IncludeSensors: true},
	}))
	obs.sweep(q.CircleSweep(physics.CircleSweepRequest{Start: vec(-10, 50), End: vec(10, 50), Radius: 0.3}))
}

// run simulates the scene and returns how many bodies it ends with and its trace.
func (sc *determinismScene) run() (int, []string) {
	h := sc.h
	tr := newGoldenTrace(h)

	for step := range determinismSteps {
		for i, id := range sc.manuals {
			h.setPos(id, 60.0+float64(i)*4.0, 8.0-float64(step)*0.04)
		}

		tr.step()

		if step%determinismSampleEvery == 0 {
			tr.query(sc.sample)
		}

		switch step {
		case determinismMutateAt:
			sc.mutate()
		case determinismRebuildAt:
			h.invalidate()
		}
	}

	bodies := 0

	for _, id := range h.spawned {
		if h.alive(id) {
			bodies++
		}
	}

	return bodies, tr.lines
}

// TestDigestIsWorkerInvariant builds a substantial scene (some 200 bodies: stacks, all 7 shape
// types, compound colliders, kinematic pushers, manual bodies, sensors, filters, edits mid-run and
// a rebuild of the Box2D world), runs it twice with a serial step and once with 4 workers, and
// requires the three traces to be the same on every tick: the state digest, every contact signal
// and every query result.
//
// The harness already compares its two shards on every tick of a run. What this adds is the
// comparison of whole runs with each other, which is where an order taken from a Go map would
// show if the two shards of one run happened to agree on it, and of worker counts.
func TestDigestIsWorkerInvariant(t *testing.T) {
	t.Parallel()

	run := func(workers int) (int, []string) {
		return newDeterminismScene(t, workers).run()
	}

	bodies0, trace0 := run(0)
	bodies0b, trace0b := run(0)
	bodies4, trace4 := run(4)

	require.GreaterOrEqual(t, bodies0, 150, "determinism scene must exercise a substantial body count")
	require.Equal(t, bodies0, bodies0b)
	requireSameTrace(t, trace0, trace0b, "the same configuration run twice produced different worlds", "")
	require.Equal(t, bodies0, bodies4)
	requireSameTrace(t, trace0, trace4, "changing the worker count changed the result", "")
	t.Logf("trace: bodies=%d ticks=%d, last %q (stable across runs and workers 0/4)",
		bodies0, len(trace0), trace0[len(trace0)-1])
}
