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

type harnessHandles struct {
	tags         cardinal.Component[harnessTag]
	transforms   cardinal.Component[physics.Transform2D]
	velocities   cardinal.Component[physics.Velocity2D]
	bodies       cardinal.Component[physics.PhysicsBody2D]
	contactBegin cardinal.SystemEvent[physics.ContactBeginEvent]
	contactEnd   cardinal.SystemEvent[physics.ContactEndEvent]
	triggerBegin cardinal.SystemEvent[physics.TriggerBeginEvent]
	triggerEnd   cardinal.SystemEvent[physics.TriggerEndEvent]
	spawned      cardinal.QuadQuery[harnessTag, physics.Transform2D, physics.Velocity2D, physics.PhysicsBody2D]
}

func harnessHandlesOf(w *cardinal.World) harnessHandles {
	tags := w.Component[harnessTag]()
	transforms := w.Component[physics.Transform2D]()
	velocities := w.Component[physics.Velocity2D]()
	bodies := w.Component[physics.PhysicsBody2D]()

	return harnessHandles{
		tags:         tags,
		transforms:   transforms,
		velocities:   velocities,
		bodies:       bodies,
		contactBegin: w.SystemEvent[physics.ContactBeginEvent](),
		contactEnd:   w.SystemEvent[physics.ContactEndEvent](),
		triggerBegin: w.SystemEvent[physics.TriggerBeginEvent](),
		triggerEnd:   w.SystemEvent[physics.TriggerEndEvent](),
		spawned:      cardinal.Query4(tags, transforms, velocities, bodies),
	}
}

func spawnBody(
	w *cardinal.World,
	role string,
	t physics.Transform2D,
	v physics.Velocity2D,
	pb physics.PhysicsBody2D,
) cardinal.EntityID {
	id := w.Create()
	w.Component[harnessTag]().Set(id, harnessTag{Role: role})
	w.Component[physics.Transform2D]().Set(id, t)
	w.Component[physics.Velocity2D]().Set(id, v)
	w.Component[physics.PhysicsBody2D]().Set(id, pb)

	return id
}

// makeWorld creates a Cardinal world at 60 Hz with the physics plugin installed, returning the
// world and the registered plugin instance (queries and Reset are methods on it).
// World gravity is set from gravity; plugin tick rate matches the world tick rate.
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
		Gravity:  gravity,
		TickRate: 60,
		Workers:  workers,
	})
	w.RegisterPlugin(p)

	return w, p
}

// newWorld creates a Cardinal world at 60 Hz with no plugin installed.
func newWorld(t *testing.T) *cardinal.World {
	t.Helper()

	debug := true
	w, err := cardinal.NewWorld(cardinal.WorldOptions{
		Project:             "wb-test",
		ShardID:             "0",
		TickRate:            60,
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
