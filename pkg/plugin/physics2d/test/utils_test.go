package physics2d_test

import (
	"reflect"
	"testing"
	"time"
	"unsafe"

	"github.com/argus-labs/world-engine/pkg/cardinal"
	"github.com/argus-labs/world-engine/pkg/cardinal/snapshot"
	physics "github.com/argus-labs/world-engine/pkg/plugin/physics2d"
	phycomp "github.com/argus-labs/world-engine/pkg/plugin/physics2d/component"
	"github.com/stretchr/testify/require"
)

// makeWorld creates a Cardinal world at 60 Hz with the physics plugin installed, returning the
// world and the registered plugin instance (queries and Reset are methods on it).
// World gravity is set from gravity; the plugin steps at the world tick rate.
// Workers stays at the serial default (0); use makeWorldWorkers for a parallel world.
func makeWorld(t *testing.T, gravity physics.Vec2) (*cardinal.World, *physics.Plugin) {
	t.Helper()
	return makeWorldWorkers(t, gravity, 0)
}

// makeWorldWorkers is makeWorld with an explicit physics.Config.Workers value
// (box2d.WorldDef.WorkerCount; results are byte-identical for every value).
func makeWorldWorkers(t *testing.T, gravity physics.Vec2, workers int) (*cardinal.World, *physics.Plugin) {
	t.Helper()
	w := newWorld(t)
	w.RegisterComponent[harnessTag]()

	p := physics.NewPlugin(physics.Config{
		Gravity: gravity,
		Workers: workers,
	})
	w.RegisterPlugin(p)

	return w, p
}

// newWorld creates a Cardinal world at 60 Hz with no plugin installed.
func newWorld(t *testing.T) *cardinal.World {
	t.Helper()
	return newWorldAt(t, 60)
}

// newWorldAt is newWorld at tickRate ticks per second.
func newWorldAt(t *testing.T, tickRate float64) *cardinal.World {
	t.Helper()

	debug := true
	w, err := cardinal.NewWorld(cardinal.WorldOptions{
		Project:             "wb-test",
		ShardID:             "0",
		TickRate:            tickRate,
		SnapshotStorageType: snapshot.StorageTypeNop,
		SnapshotRate:        1_000_000,
		Debug:               &debug,
	})
	require.NoError(t, err)

	return w
}

// newRigid returns a PhysicsBody2D with Active/Awake/SleepingAllowed true and GravityScale 1.
func newRigid(bodyType physics.BodyType, shapes ...physics.ColliderShape) physics.PhysicsBody2D {
	return phycomp.NewPhysicsBody2D(bodyType, shapes...)
}

// newRigidNoGravity is like newRigid but GravityScale 0 (e.g. zero-gravity scene bodies).
func newRigidNoGravity(bodyType physics.BodyType, shapes ...physics.ColliderShape) physics.PhysicsBody2D {
	r := phycomp.NewPhysicsBody2D(bodyType, shapes...)
	r.GravityScale = 0

	return r
}

func tickN(t *testing.T, w *cardinal.World, n int) {
	t.Helper()

	for i := range n {
		w.Tick(time.Unix(int64(i), 0))

		if t.Failed() {
			t.Fatalf("failed at tick %d", i)
		}
	}
}

func circleColliderShapes() []physics.ColliderShape {
	return []physics.ColliderShape{{
		ShapeType:    physics.ShapeTypeCircle,
		Radius:       0.5,
		Density:      1,
		Friction:     0.3,
		CategoryBits: 0xFFFF,
		MaskBits:     0xFFFF,
	}}
}

func boxColliderShapes(hx, hy float64) []physics.ColliderShape {
	return []physics.ColliderShape{{
		ShapeType:    physics.ShapeTypeBox,
		HalfExtents:  physics.Vec2{X: hx, Y: hy},
		Density:      1,
		Friction:     0.3,
		CategoryBits: 0xFFFF,
		MaskBits:     0xFFFF,
	}}
}

const epsilon = 0.001

func pairHas(a, b, x, y cardinal.EntityID) bool {
	return (a == x && b == y) || (a == y && b == x)
}

// initCardinalECS runs the same step as the shard loop before the first Tick: build ECS schedules
// and run Init-hook systems. [ecs.World.Tick] asserts initialized; physics2d_test cannot import
// cardinal/internal/ecs, so we call Init via reflection on Cardinal's embedded *ecs.World.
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
