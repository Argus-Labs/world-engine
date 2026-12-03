package physics2d_test

import (
	"fmt"
	"math"
	"testing"

	"github.com/argus-labs/world-engine/pkg/cardinal"
	physics "github.com/argus-labs/world-engine/pkg/plugin/physics2d"
	"github.com/stretchr/testify/require"
)

// TestDigestIsWorkerInvariant builds a substantial multi-body scene (180+ bodies spanning stacks,
// all 7 shape types, compound colliders, kinematic pushers, manual bodies, sensors, filters,
// mid-run mutations, and a Plugin.Reset rebuild), runs it twice at Workers: 0 (catching any Go
// map iteration order leak) and once at Workers: 4 (verifying worker-count invariance), and
// asserts all three state digests match bit for bit.
func TestDigestIsWorkerInvariant(t *testing.T) {
	t.Parallel()

	run := func(workers int) (int, uint64) {
		var (
			manuals     []cardinal.EntityID
			doomed      []cardinal.EntityID
			resizeables []cardinal.EntityID
		)

		h := newWorld(t, withWorkers(workers), withInit(func(h *worldHelper) {
			// Static terrain: wide floor, open chain valley, edge ramp, closed loop.
			h.spawn("floor", 0, groundY, ground(120))
			h.spawn("chain-valley", 0, 12, body(physics.BodyTypeStatic,
				chain(vec(24, 3), vec(12, 0), vec(0, -1), vec(-12, 0), vec(-24, 3))))
			h.spawn("edge-ramp", -40, 8, body(physics.BodyTypeStatic, edge(vec(-6, 2), vec(6, -1))))
			h.spawn("loop-bin", 45, 6, body(physics.BodyTypeStatic,
				chainLoop(vec(-5, -4), vec(-5, 4), vec(5, 4), vec(5, -4))))

			// 4 stacks of 8 boxes (32 dynamic bodies) to create dense multi-island constraint graphs.
			for s := range 4 {
				baseX := -60.0 + float64(s)*8.0

				for i := range 8 {
					y := 0.5 + float64(i)*1.02
					x := baseX + 0.02*float64(i%2)
					h.spawn(fmt.Sprintf("stack-%d-%d", s, i), x, y,
						body(physics.BodyTypeDynamic, withFriction(box(0.5, 0.5), 0.6)))
				}
			}

			// 80 mixed dynamic shapes raining onto the floor and chain valley.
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
				id := h.spawnMoving(fmt.Sprintf("rain-%02d", i), x, y,
					float64(i%5-2)*0.5, 0, pb)

				if i < 6 {
					doomed = append(doomed, id)
				} else if i < 12 {
					resizeables = append(resizeables, id)
				}
			}

			// 16 compound bodies (solid + rotated box + sensor circle).
			for i := range 16 {
				x := -30.0 + float64(i)*4.0
				h.spawn(fmt.Sprintf("compound-%02d", i), x, 36.0+float64(i%3)*2.0,
					body(physics.BodyTypeDynamic,
						atOffset(box(0.35, 0.35), -0.5, 0),
						rotatedBy(atOffset(box(0.5, 0.15), 0.4, 0.3), math.Pi/6),
						asSensor(circle(0.9)),
					))
			}

			// 10 kinematic pushers + 10 dynamic targets.
			for i := range 10 {
				y := 50.0 + float64(i)*3.0
				h.spawn(fmt.Sprintf("kpad-%02d", i), 0, y-1.5, body(physics.BodyTypeStatic, box(12, 0.5)))
				h.spawnMoving(fmt.Sprintf("kpush-%02d", i), -6, y, 2.5, 0,
					body(physics.BodyTypeKinematic, box(0.5, 0.5)))
				h.spawn(fmt.Sprintf("ktarget-%02d", i), 0, y,
					body(physics.BodyTypeDynamic, withFriction(box(0.5, 0.5), 0.2)))
			}

			// 8 manual bodies + 8 sensors in a row.
			for i := range 8 {
				x := 60.0 + float64(i)*4.0
				h.spawn(fmt.Sprintf("sensor-%02d", i), x, 4.0, body(physics.BodyTypeStatic, asSensor(circle(1.5))))
				manuals = append(manuals,
					h.spawn(fmt.Sprintf("manual-%02d", i), x, 8.0, body(physics.BodyTypeManual, box(0.4, 0.4))))
			}

			// 12 filtered pairs exercising high category bits and signed group indices.
			for i := range 12 {
				y := 90.0 + float64(i)*3.0
				cat := uint64(1) << (32 + i%16)
				group := int32(i%3 - 1)
				h.spawnMoving(fmt.Sprintf("filt-l-%02d", i), -4, y, 3, 0,
					zeroG(withFilter(box(0.4, 0.4), cat, cat, group)))
				h.spawnMoving(fmt.Sprintf("filt-r-%02d", i), 4, y, -3, 0,
					zeroG(withFilter(box(0.4, 0.4), cat, cat, group)))
			}
		}))

		for tick := range 180 {
			for i, id := range manuals {
				h.setPos(id, 60.0+float64(i)*4.0, 8.0-float64(tick)*0.04)
			}

			h.tick()

			switch tick {
			case 60:
				for _, id := range doomed {
					h.destroy(id)
				}

				for _, id := range resizeables {
					h.editShape0(id, func(sh *physics.ColliderShape) {
						sh.Friction = 0.85
						sh.Density = 2.0
					})
				}

				h.spawn("late-drop", 45, 8, body(physics.BodyTypeDynamic, circle(0.4)))
			case 120:
				h.p.Reset()
			}
		}

		return h.digest()
	}

	bodies0, hash0 := run(0)
	bodies0b, hash0b := run(0)
	bodies4, hash4 := run(4)

	require.GreaterOrEqual(t, bodies0, 150, "determinism scene must exercise a substantial body count")
	require.Equal(t, bodies0, bodies0b)
	require.Equal(t, hash0, hash0b, "the same configuration run twice produced different worlds")
	require.Equal(t, bodies0, bodies4)
	require.Equal(t, hash0, hash4, "changing the worker count changed the result")
	t.Logf("digest: bodies=%d fnv1a64=%016x (stable across runs and workers 0/4)", bodies0, hash0)
}
