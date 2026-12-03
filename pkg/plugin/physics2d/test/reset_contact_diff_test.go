package physics2d_test

import (
	"testing"

	"github.com/argus-labs/world-engine/pkg/cardinal"
	"github.com/argus-labs/world-engine/pkg/cardinal/cardinaltest"
	physics "github.com/argus-labs/world-engine/pkg/plugin/physics2d"
	"github.com/stretchr/testify/require"
)

// resetDiffScene holds the floor, sensor, falling ball, and optional second target box used to
// exercise the post-Reset synthetic contact/trigger diff.
type resetDiffScene struct {
	w      *cardinaltest.TestWorld
	p      *physics.Plugin
	floor  cardinal.EntityID
	sensor cardinal.EntityID
	ball   cardinal.EntityID
	newBox cardinal.EntityID
}

func newResetDiffScene(t *testing.T, withNewBox bool) *resetDiffScene {
	t.Helper()

	sc := &resetDiffScene{}

	sc.w = cardinaltest.NewTestWorld(t, func(w *cardinal.World) {
		physics.RegisterComponents(w)
		w.RegisterComponent[harnessTag]()

		// Register scene spawner before the plugin so Init's FullRebuildFromECS sees all bodies.
		w.RegisterSystem(funcSystem(func(w *cardinal.World) {
			spawn := func(role string, pos physics.Vec2, pb physics.PhysicsBody2D) cardinal.EntityID {
				return spawnBody(w, role, physics.Transform2D{Position: pos}, physics.Velocity2D{}, pb)
			}

			sc.floor = spawn("floor", physics.Vec2{X: 0, Y: -0.25},
				newRigid(physics.BodyTypeStatic, physics.ColliderShape{
					ShapeType:    physics.ShapeTypeBox,
					HalfExtents:  physics.Vec2{X: 20, Y: 0.25},
					Friction:     0.6,
					CategoryBits: 0x0001,
					MaskBits:     0xFFFF,
				}))
			sc.ball = spawn("ball", physics.Vec2{X: 0, Y: 5.2},
				newRigid(physics.BodyTypeDynamic, physics.ColliderShape{
					ShapeType:    physics.ShapeTypeCircle,
					Radius:       0.4,
					Friction:     0.3,
					Restitution:  0.05,
					Density:      1,
					CategoryBits: 0x0001,
					MaskBits:     0xFFFF,
				}))
			sc.sensor = spawn("sensor", physics.Vec2{X: 0, Y: 2},
				newRigid(physics.BodyTypeStatic, physics.ColliderShape{
					ShapeType:    physics.ShapeTypeCircle,
					Radius:       2.5,
					IsSensor:     true,
					CategoryBits: 0x0001,
					MaskBits:     0xFFFF,
				}))

			if withNewBox {
				sc.newBox = spawn("new_box", physics.Vec2{X: 5, Y: 1},
					newRigid(physics.BodyTypeStatic, physics.ColliderShape{
						ShapeType:    physics.ShapeTypeBox,
						HalfExtents:  physics.Vec2{X: 0.5, Y: 0.5},
						Friction:     0.5,
						CategoryBits: 0x0001,
						MaskBits:     0xFFFF,
					}))
			}
		}), cardinal.WithPhase(cardinal.Init))

		sc.p = physics.NewPlugin(physics.Config{
			Gravity:  physics.Vec2{X: 0, Y: -10},
			TickRate: 60,
		})
		w.RegisterPlugin(sc.p)
	})

	return sc
}

type emittedContactCounts struct {
	contactBeginBallFloor  int
	contactEndBallFloor    int
	triggerBeginBallSensor int
	triggerEndBallSensor   int
	contactBeginBallNewBox int
}

func (sc *resetDiffScene) stepAndCount(n int) emittedContactCounts {
	var out emittedContactCounts

	for range n {
		sc.w.Tick()

		for _, e := range sc.w.Emitted[physics.ContactBeginEvent]() {
			if pairHas(e.EntityA, e.EntityB, sc.ball, sc.floor) {
				out.contactBeginBallFloor++
			}

			if sc.newBox != 0 && pairHas(e.EntityA, e.EntityB, sc.ball, sc.newBox) {
				out.contactBeginBallNewBox++
			}
		}

		for _, e := range sc.w.Emitted[physics.ContactEndEvent]() {
			if pairHas(e.EntityA, e.EntityB, sc.ball, sc.floor) {
				out.contactEndBallFloor++
			}
		}

		for _, e := range sc.w.Emitted[physics.TriggerBeginEvent]() {
			if pairHas(e.EntityA, e.EntityB, sc.ball, sc.sensor) {
				out.triggerBeginBallSensor++
			}
		}

		for _, e := range sc.w.Emitted[physics.TriggerEndEvent]() {
			if pairHas(e.EntityA, e.EntityB, sc.ball, sc.sensor) {
				out.triggerEndBallSensor++
			}
		}
	}

	return out
}

// TestResetContactDiff_StalePairsEmitSyntheticEnds (Crash 1) verifies that when ECS teleports a
// resting ball back above the floor and sensor right before Plugin.Reset, the first post-rebuild
// step diffs persisted ActiveContacts against live overlaps and emits synthetic ContactEnd and
// TriggerEnd events, after which the ball falls again and emits fresh Begins.
func TestResetContactDiff_StalePairsEmitSyntheticEnds(t *testing.T) {
	t.Parallel()

	sc := newResetDiffScene(t, false)

	// Let ball fall through sensor and settle on floor.
	pre := sc.stepAndCount(140)
	require.Positive(t, pre.triggerBeginBallSensor, "ball should enter sensor before reset")
	require.Positive(t, pre.contactBeginBallFloor, "ball should hit floor before reset")
	require.Less(t, sc.w.Component[physics.Transform2D]().MustGet(sc.ball).Position.Y, 2.0,
		"ball should rest near floor before reset")

	// Crash 1: teleport ball back to spawn height and discard Box2D state.
	sc.w.Component[physics.Transform2D]().Set(sc.ball, physics.Transform2D{Position: physics.Vec2{X: 0, Y: 5.2}})
	sc.p.Reset()
	require.Nil(t, sc.p.Engine(), "Engine() must be nil right after Reset")

	// First tick rebuilds without stepping; next few ticks run the post-rebuild diff.
	diff := sc.stepAndCount(4)
	require.NotNil(t, sc.p.Engine(), "Engine() must be rebuilt after Reset")
	require.Positive(t, diff.contactEndBallFloor, "post-rebuild diff must emit synthetic ContactEnd for ball-floor")
	require.Positive(t, diff.triggerEndBallSensor, "post-rebuild diff must emit synthetic TriggerEnd for ball-sensor")

	// Ball falls again -> emits fresh TriggerBegin and ContactBegin and lands near the floor.
	post := sc.stepAndCount(140)
	require.Positive(t, post.triggerBeginBallSensor, "ball should emit TriggerBegin again after reset")
	require.Positive(t, post.contactBeginBallFloor, "ball should emit ContactBegin again after reset")
	require.Less(t, sc.w.Component[physics.Transform2D]().MustGet(sc.ball).Position.Y, 2.0,
		"ball ECS Y should reflect second landing via writeback")
}

// TestResetContactDiff_StaleAndNewOverlapEmitEndsAndBegin (Crash 2) verifies that when ECS moves
// a resting ball onto a different static box before Plugin.Reset, the post-rebuild diff emits
// synthetic Ends for the two stale pairs (ball-floor, ball-sensor) AND a synthetic ContactBegin
// for the new overlap (ball-newBox).
func TestResetContactDiff_StaleAndNewOverlapEmitEndsAndBegin(t *testing.T) {
	t.Parallel()

	sc := newResetDiffScene(t, true)

	// Let ball land on floor inside the sensor.
	pre := sc.stepAndCount(140)
	require.Positive(t, pre.triggerBeginBallSensor, "ball should enter sensor before reset")
	require.Positive(t, pre.contactBeginBallFloor, "ball should hit floor before reset")

	// Crash 2: move ball onto newBox (away from floor and sensor) and reset Box2D.
	sc.w.Component[physics.Transform2D]().Set(sc.ball, physics.Transform2D{Position: physics.Vec2{X: 5, Y: 1.3}})
	sc.p.Reset()

	// Rebuild tick + diff tick emit both stale Ends and the new ContactBegin.
	diff := sc.stepAndCount(5)
	require.NotNil(t, sc.p.Engine(), "Engine() must be rebuilt after Reset")
	require.Positive(t, diff.contactEndBallFloor, "post-rebuild diff must emit synthetic ContactEnd for ball-floor")
	require.Positive(t, diff.triggerEndBallSensor, "post-rebuild diff must emit synthetic TriggerEnd for ball-sensor")
	require.Positive(t, diff.contactBeginBallNewBox,
		"post-rebuild diff must emit synthetic ContactBegin for ball-newBox")
}
