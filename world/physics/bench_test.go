package physics_test

import (
	"bytes"
	"fmt"
	"math"
	"testing"

	"github.com/argus-labs/world-engine/world/physics"
)

// The benchmarks of the physics package. They drive a plain world.World the way a host does: one
// Tick per tick, each running the test game's Update and so one Space.Step. Scenes step at 60 Hz:
//
//	sparse       dynamic circles 8 m apart in zero gravity, all drifting: every body awake, no
//	             pair ever touching.
//	pile         one-metre boxes at rest on a ground, in pyramids and stacks, with sleeping
//	             turned off: every body awake, about 1.3 touching pairs a body.
//	pile-asleep  the same pile with sleeping allowed, after it has fallen asleep.

const (
	benchSparse     = "sparse"
	benchPile       = "pile"
	benchPileAsleep = "pile-asleep"

	benchSettleTicks = 300
	benchSettleCap   = 1800
)

// benchTick runs one tick without the per-tick checks of worldHelper.tick.
func benchTick(b *testing.B, h *worldHelper) {
	b.Helper()

	if _, err := h.h.World().Tick(); err != nil {
		b.Fatalf("tick: %v", err)
	}
}

func benchAwake(h *worldHelper) int {
	n := 0

	for _, pb := range h.space().Bodies.All() {
		if pb.BodyType != physics.BodyTypeStatic && pb.Awake {
			n++
		}
	}

	return n
}

func benchSpawnSparse(h *worldHelper, n int) {
	const spacing = 8.0

	cols := int(math.Ceil(math.Sqrt(float64(n))))

	for i := range n {
		h.spawnMoving("c", float64(i%cols)*spacing, float64(i/cols)*spacing, 0.3, 0.2,
			body(physics.BodyTypeDynamic, circle(0.5)))
	}
}

func benchSpawnPile(h *worldHelper, n int, sleepingAllowed bool) {
	const (
		unitWidth   = 24.0
		pyramidBase = 8
		rowPitch    = 1.05
		stackPitch  = 1.5
	)

	units := (n + 99) / 100
	halfWidth := float64(units)*unitWidth/2 + 4
	h.spawn("ground", halfWidth-4, -1, ground(halfWidth))

	left := n
	place := func(x, y float64) {
		if left == 0 {
			return
		}

		pb := body(physics.BodyTypeDynamic, withFriction(box(0.5, 0.5), 0.6))
		pb.SleepingAllowed = sleepingAllowed
		h.spawn("box", x, y, pb)

		left--
	}

	for u := range units {
		x0 := float64(u) * unitWidth

		for row := range pyramidBase {
			for i := range pyramidBase - row {
				place(x0+(float64(i)+float64(row)/2)*rowPitch, 0.5+float64(row))
			}
		}

		for stack := range 7 {
			height := 10
			if stack == 6 {
				height = 4
			}

			for level := range height {
				place(x0+10+float64(stack)*stackPitch, 0.5+float64(level))
			}
		}
	}
}

func benchScene(b *testing.B, kind string, n int) *worldHelper {
	b.Helper()

	opts := []worldOption{}
	if kind == benchSparse {
		opts = append(opts, withZeroGravity())
	}

	h := newWorld(b, opts...)

	switch kind {
	case benchSparse:
		benchSpawnSparse(h, n)
		h.tickN(10)
	case benchPile:
		benchSpawnPile(h, n, false)
		h.tickN(benchSettleTicks)
	case benchPileAsleep:
		benchSpawnPile(h, n, true)
		h.tickN(benchSettleTicks)

		for benchAwake(h) != 0 {
			if h.tickNum() == benchSettleCap {
				b.Fatalf("%d boxes of the pile are still awake after %d ticks", benchAwake(h), benchSettleCap)
			}

			benchTick(b, h)
		}
	default:
		b.Fatalf("unknown scene %q", kind)
	}

	b.ReportMetric(float64(len(h.space().Touching())), "pairs")
	b.ReportMetric(float64(benchAwake(h)), "awake")
	b.ReportAllocs()

	return h
}

func benchMatrix(b *testing.B, run func(b *testing.B, h *worldHelper)) {
	b.Helper()

	for _, n := range []int{200, 2000} {
		b.Run(fmt.Sprintf("bodies=%d", n), func(b *testing.B) {
			for _, kind := range []string{benchSparse, benchPile, benchPileAsleep} {
				b.Run(kind, func(b *testing.B) {
					run(b, benchScene(b, kind, n))
				})
			}
		})
	}
}

// BenchmarkTick is one tick of a running world: sync, step, contact diff and write-back.
func BenchmarkTick(b *testing.B) {
	benchMatrix(b, func(b *testing.B, h *worldHelper) {
		b.Helper()

		for b.Loop() {
			benchTick(b, h)
		}
	})
}

// BenchmarkRestore is snapshot decode of the scene into a new world: decoding the state and
// the space's OnRestore, which builds a Box2D world from the tables.
func BenchmarkRestore(b *testing.B) {
	benchMatrix(b, func(b *testing.B, h *worldHelper) {
		b.Helper()

		var engBuf, userBuf bytes.Buffer
		if err := h.h.World().EncodeEngineState(&engBuf); err != nil {
			b.Fatalf("encode engine: %v", err)
		}

		if err := h.g.Snapshot(&userBuf); err != nil {
			b.Fatalf("snapshot: %v", err)
		}

		engBytes := engBuf.Bytes()
		userBytes := userBuf.Bytes()

		for b.Loop() {
			b.StopTimer()

			w, g := h.buildRaw()

			b.StartTimer()

			if err := w.DecodeEngineState(engBytes, func() error {
				return g.Restore(bytes.NewReader(userBytes))
			}); err != nil {
				b.Fatalf("restore: %v", err)
			}

			b.StopTimer()

			if _, live := physics.TrackedCount(g.space); live != h.space().Bodies.Len() {
				b.Fatalf("the restored world has %d bodies, the scene %d", live, h.space().Bodies.Len())
			}

			_ = w.Close()

			b.StartTimer()
		}
	})
}

// BenchmarkStepWorkers is a tick of falling balls at several worker counts.
func BenchmarkStepWorkers(b *testing.B) {
	for _, n := range []int{100, 1000} {
		for _, workers := range []int{0, 4} {
			b.Run(fmt.Sprintf("bodies=%d/workers=%d", n, workers), func(b *testing.B) {
				h := newWorld(b, withWorkers(workers))

				floor := withFilter(withFriction(box(200, 1), 0.5), 0xFFFF, 0xFFFF, 0)
				floor.Density = 0
				h.spawn("floor", 0, -5, body(physics.BodyTypeStatic, floor))

				ball := withFilter(withRestitution(circle(0.5), 0.2), 0xFFFF, 0xFFFF, 0)
				cols := int(math.Ceil(math.Sqrt(float64(n))))

				for i := range n {
					h.spawn("ball", float64(i%cols)*2-float64(cols), float64(i/cols)*2+5,
						body(physics.BodyTypeDynamic, ball))
				}

				h.tickN(10)
				b.ReportAllocs()

				for b.Loop() {
					benchTick(b, h)
				}
			})
		}
	}
}

// benchQueryScene is a grid of circles and boxes for the query benchmarks.
func benchQueryScene(b *testing.B) *worldHelper {
	b.Helper()

	h := newWorld(b, withZeroGravity())

	for i := range 40 {
		for j := range 40 {
			shape := circle(0.4)
			if (i+j)%2 == 0 {
				shape = box(0.4, 0.4)
			}

			h.spawn("q", float64(i)*2, float64(j)*2, body(physics.BodyTypeStatic, shape))
		}
	}

	h.tick()
	b.ReportAllocs()

	return h
}

func BenchmarkRaycast(b *testing.B) {
	h := benchQueryScene(b)
	s := h.space()

	var hit physics.RaycastResult

	for b.Loop() {
		hit = s.Raycast(physics.RaycastRequest{Origin: vec(-5, 39), End: vec(100, 41)})
	}

	if !hit.Hit {
		b.Fatal("the ray hit nothing")
	}
}

func BenchmarkOverlapAABB(b *testing.B) {
	h := benchQueryScene(b)
	s := h.space()

	var hits []physics.OverlapHit

	for b.Loop() {
		hits = s.OverlapAABB(physics.AABBOverlapRequest{Min: vec(10, 10), Max: vec(20, 20)})
	}

	if len(hits) == 0 {
		b.Fatal("the box overlapped nothing")
	}
}

func BenchmarkCircleSweep(b *testing.B) {
	h := benchQueryScene(b)
	s := h.space()

	var hit physics.CircleSweepResult

	for b.Loop() {
		hit = s.CircleSweep(physics.CircleSweepRequest{Start: vec(-5, 39), End: vec(100, 41), Radius: 0.3})
	}

	if !hit.Hit {
		b.Fatal("the sweep hit nothing")
	}
}
