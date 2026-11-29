package physics2d_test

import (
	"testing"

	"github.com/argus-labs/world-engine/pkg/cardinal"
	physics "github.com/argus-labs/world-engine/pkg/plugin/physics2d"
)

// funcSystem adapts a plain function to cardinal.System for test setups.
type funcSystem func(w *cardinal.World)

func (f funcSystem) Run(w *cardinal.World) { f(w) }

type harnessTag struct {
	Role string `json:"role"`
}

func (harnessTag) Name() string { return "physics2d_e2e_harness_tag" }

type spawnArchetype struct {
	Tag harnessTag
	T   physics.Transform2D
	V   physics.Velocity2D
	PB  physics.PhysicsBody2D
}

// makeWorld creates a Cardinal TestWorld at 60 Hz with the physics plugin registered (serial
// Workers: 0), runs setup (if non-nil) after registering the plugin, and runs Init systems.
func makeWorld(
	t *testing.T,
	gravity physics.Vec2,
	setup func(w *cardinal.World, p *physics.Plugin),
) (*cardinal.TestWorld, *physics.Plugin) {
	t.Helper()
	return makeWorldWorkers(t, gravity, 0, setup)
}

// makeWorldWorkers is makeWorld with an explicit physics.Config.Workers value.
func makeWorldWorkers(
	t *testing.T,
	gravity physics.Vec2,
	workers int,
	setup func(w *cardinal.World, p *physics.Plugin),
) (*cardinal.TestWorld, *physics.Plugin) {
	t.Helper()

	var p *physics.Plugin

	tw := cardinal.NewTestWorld(t, func(w *cardinal.World) {
		w.RegisterComponent[harnessTag]()

		p = physics.NewPlugin(physics.Config{
			Gravity:  gravity,
			TickRate: 60,
			Workers:  workers,
		})
		w.RegisterPlugin(p)

		if setup != nil {
			setup(w, p)
		}
	})

	return tw, p
}

// newRigid returns a PhysicsBody2D with Active/Awake/SleepingAllowed true and GravityScale 1.
func newRigid(bodyType physics.BodyType, shapes ...physics.ColliderShape) physics.PhysicsBody2D {
	return physics.NewPhysicsBody2D(bodyType, shapes...)
}

// newRigidNoGravity is like newRigid with GravityScale 0.
func newRigidNoGravity(bodyType physics.BodyType, shapes ...physics.ColliderShape) physics.PhysicsBody2D {
	r := physics.NewPhysicsBody2D(bodyType, shapes...)
	r.GravityScale = 0

	return r
}

func tickN(t *testing.T, w *cardinal.TestWorld, n int) {
	t.Helper()

	for i := range n {
		w.Tick()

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
