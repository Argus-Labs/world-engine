package physics2d_test

import (
	"fmt"
	"math"
	"reflect"
	"runtime"
	"testing"
	"time"
	"unsafe"

	"github.com/argus-labs/world-engine/pkg/cardinal"
	"github.com/argus-labs/world-engine/pkg/cardinal/snapshot"
	physics "github.com/argus-labs/world-engine/pkg/plugin/physics2d"
)

// ---------------------------------------------------------------------------
// Helpers
// ---------------------------------------------------------------------------

// benchWorld creates a Cardinal world suitable for benchmarks (no logging), returning the world
// and the registered plugin instance. workers is the physics Config.Workers for this world
// (0 = serial); results are byte-identical for every value, so it is a throughput knob only.
func benchWorld(b *testing.B, gravity physics.Vec2, workers int) (*cardinal.World, *physics.Plugin) {
	b.Helper()

	debug := true

	w, err := cardinal.NewWorld(cardinal.WorldOptions{
		Project:             "bench",
		ShardID:             "0",
		TickRate:            60,
		SnapshotStorageType: snapshot.StorageTypeNop,
		SnapshotRate:        1_000_000,
		Debug:               &debug,
	})
	if err != nil {
		b.Fatal(err)
	}

	w.RegisterComponent[harnessTag]()

	plugin := physics.NewPlugin(physics.Config{
		Gravity:  gravity,
		TickRate: 60,
		Workers:  workers,
	})
	w.RegisterPlugin(plugin)

	return w, plugin
}

// benchTickN ticks the world n times without test failure checks.
func benchTickN(w *cardinal.World, n int) {
	for i := range n {
		w.Tick(time.Unix(int64(i), 0))
	}
}

// initCardinalECS runs the same step as the shard loop before the first Tick: build ECS schedules
// and run Init-phase systems. Benchmarks use cardinal.NewWorld directly (not NewTestWorld, which
// encodes a snapshot on every tick), so they reach Cardinal's embedded *ecs.World here.
func initCardinalECS(w *cardinal.World) {
	v := reflect.ValueOf(w).Elem()

	f := v.FieldByName("world")
	if !f.IsValid() {
		panic("cardinal.World: missing embedded ecs world field")
	}

	inner := reflect.NewAt(f.Type(), unsafe.Pointer(f.UnsafeAddr())).Elem()

	m := inner.MethodByName("Init")
	if !m.IsValid() {
		panic("ecs.World: missing Init method")
	}

	m.Call(nil)
}

// ---------------------------------------------------------------------------
// BenchmarkStep — N dynamic circles falling onto a static floor.
// Measures broadphase + narrowphase + solver throughput per tick.
// ---------------------------------------------------------------------------

func BenchmarkStep(b *testing.B) {
	for _, n := range []int{100, 500, 1000, 5000} {
		b.Run(fmt.Sprintf("Bodies_%d", n), func(b *testing.B) {
			stepBenchScene(b, n, 0)
		})
	}
}

// BenchmarkStepWorkers is BenchmarkStep with the physics worker pool at the
// full core count (Config.Workers = NumCPU). Only the scene sizes where the
// engine's per-stage grains can actually fan out are interesting.
func BenchmarkStepWorkers(b *testing.B) {
	for _, n := range []int{1000, 5000} {
		b.Run(fmt.Sprintf("Bodies_%d", n), func(b *testing.B) {
			stepBenchScene(b, n, runtime.NumCPU())
		})
	}
}

// stepBenchScene runs the shared falling-circles step scene at the given body
// count and physics worker count.
func stepBenchScene(b *testing.B, n, workers int) {
	b.Helper()
	w, _ := benchWorld(b, physics.Vec2{X: 0, Y: -10}, workers)
	bodyCount := n

	w.RegisterSystem(funcSystem(func(w *cardinal.World) {
		if w.TickHeight() != 0 {
			return
		}
		// Static floor.
		row := w.Create[spawnArchetype]()
		row.Set(harnessTag{Role: "floor"})
		row.Set(physics.Transform2D{Position: physics.Vec2{X: 0, Y: -5}})
		row.Set(physics.Velocity2D{})
		row.Set(newRigid(physics.BodyTypeStatic, physics.ColliderShape{
			ShapeType:    physics.ShapeTypeBox,
			HalfExtents:  physics.Vec2{X: 200, Y: 1},
			Friction:     0.5,
			CategoryBits: 0xFFFF,
			MaskBits:     0xFFFF,
		}))

		// Spawn N dynamic circles in a grid above the floor.
		cols := int(math.Ceil(math.Sqrt(float64(bodyCount))))
		for i := range bodyCount {
			col := i % cols
			rowIdx := i / cols
			x := float64(col)*2.0 - float64(cols)
			y := float64(rowIdx)*2.0 + 5.0

			r := w.Create[spawnArchetype]()
			r.Set(harnessTag{Role: "ball"})
			r.Set(physics.Transform2D{Position: physics.Vec2{X: x, Y: y}})
			r.Set(physics.Velocity2D{})
			r.Set(newRigid(physics.BodyTypeDynamic, physics.ColliderShape{
				ShapeType:    physics.ShapeTypeCircle,
				Radius:       0.5,
				Density:      1,
				Friction:     0.3,
				Restitution:  0.2,
				CategoryBits: 0xFFFF,
				MaskBits:     0xFFFF,
			}))
		}
	}), cardinal.WithPhase(cardinal.Init))

	initCardinalECS(w)
	// Warm up: let bodies settle a bit.
	benchTickN(w, 10)

	b.ResetTimer()

	for i := range b.N {
		w.Tick(time.Unix(int64(100+i), 0))
	}
}

// ---------------------------------------------------------------------------
// BenchmarkRaycast — raycast through a scene with N scattered bodies.
// ---------------------------------------------------------------------------

func BenchmarkRaycast(b *testing.B) {
	for _, n := range []int{100, 500, 1000, 5000} {
		b.Run(fmt.Sprintf("Bodies_%d", n), func(b *testing.B) {
			w, p := benchWorld(b, physics.Vec2{X: 0, Y: 0}, 0)
			bodyCount := n

			w.RegisterSystem(gridSpawnSystem(bodyCount), cardinal.WithPhase(cardinal.Init))

			initCardinalECS(w)
			benchTickN(w, 2) // rebuild + settle

			b.ResetTimer()

			for range b.N {
				p.Raycast(physics.RaycastRequest{
					Origin: physics.Vec2{X: -500, Y: 0},
					End:    physics.Vec2{X: 500, Y: 0},
					Filter: &physics.Filter{
						CategoryBits:   0xFFFF,
						MaskBits:       0xFFFF,
						IncludeSensors: false,
					},
				})
			}
		})
	}
}

// ---------------------------------------------------------------------------
// BenchmarkOverlapAABB — AABB overlap query in a dense scene.
// ---------------------------------------------------------------------------

func BenchmarkOverlapAABB(b *testing.B) {
	for _, n := range []int{100, 500, 1000, 5000} {
		b.Run(fmt.Sprintf("Bodies_%d", n), func(b *testing.B) {
			w, p := benchWorld(b, physics.Vec2{X: 0, Y: 0}, 0)
			bodyCount := n

			w.RegisterSystem(gridSpawnSystem(bodyCount), cardinal.WithPhase(cardinal.Init))

			initCardinalECS(w)
			benchTickN(w, 2)

			b.ResetTimer()

			for range b.N {
				p.OverlapAABB(physics.AABBOverlapRequest{
					Min: physics.Vec2{X: -10, Y: -10},
					Max: physics.Vec2{X: 10, Y: 10},
					Filter: &physics.Filter{
						CategoryBits:   0xFFFF,
						MaskBits:       0xFFFF,
						IncludeSensors: false,
					},
				})
			}
		})
	}
}

// ---------------------------------------------------------------------------
// BenchmarkCircleSweep — circle sweep through a dense scene.
// ---------------------------------------------------------------------------

func BenchmarkCircleSweep(b *testing.B) {
	for _, n := range []int{100, 500, 1000, 5000} {
		b.Run(fmt.Sprintf("Bodies_%d", n), func(b *testing.B) {
			w, p := benchWorld(b, physics.Vec2{X: 0, Y: 0}, 0)
			bodyCount := n

			w.RegisterSystem(gridSpawnSystem(bodyCount), cardinal.WithPhase(cardinal.Init))

			initCardinalECS(w)
			benchTickN(w, 2)

			b.ResetTimer()

			for range b.N {
				p.CircleSweep(physics.CircleSweepRequest{
					Start:  physics.Vec2{X: -500, Y: 0},
					End:    physics.Vec2{X: 500, Y: 0},
					Radius: 2.0,
					Filter: &physics.Filter{
						CategoryBits:   0xFFFF,
						MaskBits:       0xFFFF,
						IncludeSensors: false,
					},
				})
			}
		})
	}
}

// gridSpawnSystem returns a system that spawns count static circles in a grid on tick 0.
func gridSpawnSystem(count int) funcSystem {
	return func(w *cardinal.World) {
		if w.TickHeight() != 0 {
			return
		}

		cols := int(math.Ceil(math.Sqrt(float64(count))))
		spacing := 3.0

		for i := range count {
			col := i % cols
			rowIdx := i / cols
			x := float64(col)*spacing - float64(cols)*spacing/2
			y := float64(rowIdx)*spacing - float64(cols)*spacing/2

			r := w.Create[spawnArchetype]()
			r.Set(harnessTag{Role: "grid"})
			r.Set(physics.Transform2D{Position: physics.Vec2{X: x, Y: y}})
			r.Set(physics.Velocity2D{})
			r.Set(newRigid(physics.BodyTypeStatic, physics.ColliderShape{
				ShapeType:    physics.ShapeTypeCircle,
				Radius:       1.0,
				Friction:     0.3,
				CategoryBits: 0xFFFF,
				MaskBits:     0xFFFF,
			}))
		}
	}
}
