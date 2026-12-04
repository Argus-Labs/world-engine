package physics2d

import (
	"github.com/argus-labs/world-engine/pkg/box2d"
	"github.com/argus-labs/world-engine/pkg/plugin/physics2d/component"
)

// writeback reads post-step positions, rotations, velocities, and awake state from Box2D and
// writes them in place into ECS Transform2D, Velocity2D, and PhysicsBody2D, updating each tracked
// body's shadow so the next reconcile sees no diff.
//
// Iteration is driven by entities (ECS iteration order), never by Go maps, so write order is
// deterministic. Writeback applies to dynamic and kinematic bodies only: static bodies never move
// and manual bodies are ECS-owned. Entities whose reconcile failed in the most recent pass are
// skipped so their pending ECS edits survive for the next attempt.
//
// Awake is mirrored back on change so the component tracks solver sleep state instead of freezing
// at its creation value. Disabled bodies are skipped because IsBodyAwake reads false for them due
// to disablement rather than sleep.
func (rt *runtime) writeback(bodies bodyQuery) {
	if rt.world == nil {
		return
	}

	for id, row := range bodies.All() {
		tb, ok := rt.bodies[id]
		if !ok {
			continue
		}

		if _, failed := rt.reconcileFailed[id]; failed {
			continue
		}

		pb := row.C
		if pb.BodyType == component.BodyTypeStatic || pb.BodyType == component.BodyTypeManual {
			continue
		}

		bodyID := tb.bodyID
		pos := rt.world.BodyPosition(bodyID)
		angle := box2d.RotGetAngle(rt.world.BodyRotation(bodyID))
		lv := rt.world.BodyLinearVelocity(bodyID)
		av := rt.world.BodyAngularVelocity(bodyID)
		awake := rt.world.IsBodyAwake(bodyID)

		t := component.Transform2D{
			Position: component.Vec2{X: pos.X, Y: pos.Y},
			Rotation: angle,
		}
		v := component.Velocity2D{
			Linear:  component.Vec2{X: lv.X, Y: lv.Y},
			Angular: av,
		}

		*row.A = t
		*row.B = v

		if pb.Active && pb.Awake != awake {
			pb.Awake = awake
		}

		tb.shadow.transform = t
		tb.shadow.velocity = v

		if pb.Active {
			tb.shadow.physicsBody.Awake = awake
		}
	}
}
