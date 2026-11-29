package physics2d_test

import (
	"testing"

	"github.com/argus-labs/world-engine/pkg/cardinal"
	physics "github.com/argus-labs/world-engine/pkg/plugin/physics2d"
	"github.com/stretchr/testify/require"
)

// sustainedSensorScene builds a zero-gravity world with a static box sensor at the origin and a
// dynamic, never-sleeping ball that starts outside the sensor. The ball is teleported into the
// sensor on a later (normal) tick so Box2D fires a TriggerBegin on the overlap transition and the
// pair is persisted in ActiveContacts — the precondition for the spurious-TriggerEnd bug.
func sustainedSensorScene(t *testing.T) (*cardinal.TestWorld, *physics.Plugin, cardinal.EntityID, cardinal.EntityID) {
	t.Helper()

	var (
		sensorID cardinal.EntityID
		ballID   cardinal.EntityID
	)

	tw, p := makeWorld(t, physics.Vec2{}, func(w *cardinal.World, p *physics.Plugin) {
		w.RegisterSystem(funcSystem(func(w *cardinal.World) {
			spawn := func(role string, pos physics.Vec2, pb physics.PhysicsBody2D) cardinal.EntityID {
				row := w.Create[spawnArchetype]()
				row.Set(harnessTag{Role: role})
				row.Set(physics.Transform2D{Position: pos})
				row.Set(physics.Velocity2D{})
				row.Set(pb)

				return row.ID()
			}

			sensorID = spawn("sensor", physics.Vec2{X: 0, Y: 0}, newRigidNoGravity(
				physics.BodyTypeStatic, physics.ColliderShape{
					ShapeType:    physics.ShapeTypeBox,
					HalfExtents:  physics.Vec2{X: 3, Y: 3},
					IsSensor:     true,
					CategoryBits: 1,
					MaskBits:     ^uint64(0),
				}))

			ball := newRigidNoGravity(physics.BodyTypeDynamic, physics.ColliderShape{
				ShapeType:    physics.ShapeTypeCircle,
				Radius:       0.5,
				Density:      1,
				Friction:     0.3,
				CategoryBits: 1,
				MaskBits:     ^uint64(0),
			})
			ball.SleepingAllowed = false
			ballID = spawn("ball", physics.Vec2{X: 10, Y: 10}, ball) // start outside the sensor
		}), cardinal.WithPhase(cardinal.Init))
	})

	return tw, p, sensorID, ballID
}

// enterSensor ticks the rebuild-diff tick first (so the overlap is not suppressed as a
// co-located build-time overlap), then teleports the ball into the sensor and ticks until a
// TriggerBegin for the pair is observed, persisting it in ActiveContacts.
func enterSensor(t *testing.T, tw *cardinal.TestWorld, sensorID, ballID cardinal.EntityID) {
	t.Helper()

	// Tick the post-rebuild diff once so the next tick is a normal step that fires sensor begins.
	tw.Tick()

	tw.Entity(ballID).Set(physics.Transform2D{Position: physics.Vec2{X: 0, Y: 0}})

	var began int

	for range 10 {
		tw.Tick()

		for _, e := range tw.Emitted[physics.TriggerBeginEvent]() {
			if pairHas(e.EntityA, e.EntityB, sensorID, ballID) {
				began++
			}
		}

		if began > 0 {
			break
		}
	}

	require.Positive(t, began, "ball must emit TriggerBegin for the sensor before reset")
}

// TestResetContactDiff_SustainedSensorOverlapEmitsNoTriggerEnd is the regression test for the
// spurious-TriggerEnd-after-rebuild bug. A sensor pair persisted in ActiveContacts that still
// overlaps after the rebuild must NOT emit a TriggerEnd on the post-rebuild diff tick. Before
// the fix, the diff's End loop treated every persisted sensor pair as "gone" — sensor pairs are
// structurally absent from the live solid contact list (Box2D sensors never create contacts) —
// and emitted a TriggerEnd while the overlap persisted, desynchronizing game code that latches
// trigger state on Begin/End.
func TestResetContactDiff_SustainedSensorOverlapEmitsNoTriggerEnd(t *testing.T) {
	t.Parallel()

	tw, p, sensorID, ballID := sustainedSensorScene(t)
	enterSensor(t, tw, sensorID, ballID)

	// Discard Box2D state; the next ticks rebuild from ECS (ball still inside) and run the diff.
	p.Reset()
	require.Nil(t, p.Engine(), "Engine() must be nil right after Reset")

	// Rebuild tick + diff tick(s). The sustained overlap must NOT emit a TriggerEnd.
	var ended int

	for range 5 {
		tw.Tick()

		for _, e := range tw.Emitted[physics.TriggerEndEvent]() {
			if pairHas(e.EntityA, e.EntityB, sensorID, ballID) {
				ended++
			}
		}
	}

	require.Zero(t, ended, "sustained sensor overlap must not emit a spurious TriggerEnd after rebuild")
}

// TestResetContactDiff_GoneSensorOverlapStillEmitsTriggerEnd verifies the fix does not
// over-correct: a persisted sensor pair whose overlap is genuinely gone after the rebuild (the
// visitor was moved out of the sensor) still emits a TriggerEnd on the post-rebuild diff tick.
func TestResetContactDiff_GoneSensorOverlapStillEmitsTriggerEnd(t *testing.T) {
	t.Parallel()

	tw, p, sensorID, ballID := sustainedSensorScene(t)
	enterSensor(t, tw, sensorID, ballID)

	// Move the ball far outside the sensor (box spans [-3,3]^2; (40,40) is well clear), then reset.
	tw.Entity(ballID).Set(physics.Transform2D{Position: physics.Vec2{X: 40, Y: 40}})
	p.Reset()

	var ended int

	for range 5 {
		tw.Tick()

		for _, e := range tw.Emitted[physics.TriggerEndEvent]() {
			if pairHas(e.EntityA, e.EntityB, sensorID, ballID) {
				ended++
			}
		}
	}

	require.Equal(t, 1, ended, "gone sensor overlap must emit exactly one TriggerEnd after rebuild")
}
