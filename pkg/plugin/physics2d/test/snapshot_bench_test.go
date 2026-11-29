package physics2d_test

import (
	"fmt"
	"math"
	"testing"
	"time"

	"github.com/argus-labs/world-engine/pkg/cardinal"
	"github.com/argus-labs/world-engine/pkg/cardinal/snapshot"
	physics "github.com/argus-labs/world-engine/pkg/plugin/physics2d"
)

// Benchmarks for Cardinal's snapshot path, measured through a real physics scene.
//
// These live in physics2d_test rather than pkg/cardinal because pkg/cardinal cannot import a plugin
// (import cycle). They exercise production-shaped components, including nested immutable slices.
//
// The matrix deliberately runs with Debug off. Debug on forces the full ToProto graph build on every
// tick regardless of SnapshotRate (World.Tick), which is not how production runs and makes per-tick
// numbers unusable as a snapshot-path baseline.

// snapshotBenchWarmupTicks is how far the scene is driven before any measurement, so that the
// timed loop only ever sees the steady state (see BenchmarkSnapshotTick). Per-tick cost was
// observed to stop drifting by tick ~400 at 5000 bodies; 600 leaves margin.
const snapshotBenchWarmupTicks = 600

// snapshotBenchWorld creates a production-shaped world: debug off, Nop snapshot storage, and the
// given snapshot rate. Rate 1_000_000 means "never snapshot" over a benchmark run.
func snapshotBenchWorld(b *testing.B, rate uint32, bodies, warmup int) *cardinal.World {
	b.Helper()
	b.Setenv("LOG_LEVEL", "disabled")

	debug := false

	w, err := cardinal.NewWorld(cardinal.WorldOptions{
		Project:             "bench",
		ShardID:             "0",
		TickRate:            60,
		SnapshotStorageType: snapshot.StorageTypeNop,
		SnapshotRate:        rate,
		Debug:               &debug,
	})
	if err != nil {
		b.Fatal(err)
	}

	w.RegisterComponent[harnessTag]()
	// Zero gravity, together with restingBodiesSystem's spacing, makes every tick identical:
	// nothing accelerates, nothing collides, nothing changes state.
	w.RegisterPlugin(physics.NewPlugin(physics.Config{
		Gravity:  physics.Vec2{},
		TickRate: 60,
	}))
	w.RegisterSystem(restingBodiesSystem(bodies), cardinal.WithPhase(cardinal.Init))
	initCardinalECS(w)
	benchTickN(w, warmup)

	return w
}

// restingBodiesSystem spawns a static floor plus count dynamic circles on tick 0, in the same grid
// and with the same components and shapes as BenchmarkStep's scene, but at rest: zero gravity and
// a 1.0 gap between circles ensure the scene stops evolving so ns/op does not depend on b.N.
func restingBodiesSystem(count int) funcSystem {
	return func(w *cardinal.World) {
		if w.TickHeight() != 0 {
			return
		}

		floor := w.Create[spawnArchetype]()
		floor.Set(harnessTag{Role: "floor"})
		floor.Set(physics.Transform2D{Position: physics.Vec2{X: 0, Y: -5}})
		floor.Set(physics.Velocity2D{})
		floor.Set(newRigid(physics.BodyTypeStatic, physics.ColliderShape{
			ShapeType:    physics.ShapeTypeBox,
			HalfExtents:  physics.Vec2{X: 200, Y: 1},
			Friction:     0.5,
			CategoryBits: 0xFFFF,
			MaskBits:     0xFFFF,
		}))

		cols := int(math.Ceil(math.Sqrt(float64(count))))
		for i := range count {
			col := i % cols
			rowIdx := i / cols
			r := w.Create[spawnArchetype]()
			r.Set(harnessTag{Role: "ball"})
			r.Set(physics.Transform2D{Position: physics.Vec2{
				X: float64(col)*2.0 - float64(cols),
				Y: float64(rowIdx)*2.0 + 5.0,
			}})
			r.Set(physics.Velocity2D{})
			r.Set(newRigidNoGravity(physics.BodyTypeDynamic, physics.ColliderShape{
				ShapeType:    physics.ShapeTypeCircle,
				Radius:       0.5,
				Density:      1,
				Friction:     0.3,
				Restitution:  0.2,
				CategoryBits: 0xFFFF,
				MaskBits:     0xFFFF,
			}))
		}
	}
}

// BenchmarkSnapshotTick measures whole-tick cost across the production configuration matrix.
// Rate 1_000_000 never snapshots (physics-only floor), Rate 50 matches production templates, and
// Rate 1 snapshots every tick.
func BenchmarkSnapshotTick(b *testing.B) {
	for _, bodies := range []int{1000, 5000} {
		for _, rate := range []uint32{1_000_000, 50, 1} {
			b.Run(fmt.Sprintf("Bodies_%d/Rate_%d", bodies, rate), func(b *testing.B) {
				w := snapshotBenchWorld(b, rate, bodies, snapshotBenchWarmupTicks)
				b.ReportAllocs()
				b.ResetTimer()

				for i := range b.N {
					w.Tick(time.Unix(int64(100+i), 0))
				}
			})
		}
	}
}
