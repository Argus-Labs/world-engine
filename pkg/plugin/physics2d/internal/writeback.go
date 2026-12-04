package internal

import (
	"github.com/argus-labs/world-engine/pkg/box2d"
	"github.com/argus-labs/world-engine/pkg/cardinal"
	"github.com/argus-labs/world-engine/pkg/plugin/physics2d/component"
)

// writeback reads post-step positions, rotations, velocities, and awake state from Box2D and
// writes them into ECS Transform2D, Velocity2D, and PhysicsBody2D, updating each tracked body's
// shadow so the next reconcile sees no diff.
//
// Iteration is driven by entities (ECS iteration order), never by Go maps, so write order is
// deterministic. Writeback applies to dynamic and kinematic bodies only: static bodies never move
// and manual bodies are ECS-owned. Entities whose reconcile failed in the most recent pass are
// skipped so their pending ECS edits survive for the next attempt.
//
// Awake is mirrored back on change so the component tracks solver sleep state instead of freezing
// at its creation value. Disabled bodies are skipped because IsBodyAwake reads false for them due
// to disablement rather than sleep.
//
// Velocity is mirrored back only for active bodies. A disabled body has no solver state, so
// BodyLinearVelocity/BodyAngularVelocity read zero there — that zero is an artifact of
// disablement, not rest, and is not written back. Velocity2D therefore survives a temporary
// disable in ECS and the shadow; the reconciler pushes it into Box2D on re-enable (see
// reconcileExistingBody's enabledThisTick force-push).
func (rt *Runtime) writeback(entities func(yield func(cardinal.Entity) bool)) {
	if rt.world == nil {
		return
	}

	for entity := range entities {
		id := entity.ID()

		tb, ok := rt.bodies[id]
		if !ok {
			continue
		}

		if _, failed := rt.reconcileFailed[id]; failed {
			continue
		}

		pb := entity.Get[component.PhysicsBody2D]()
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

		entity.Set(t)

		if pb.Active {
			entity.Set(v)
		}

		if pb.Active && pb.Awake != awake {
			pb.Awake = awake
			entity.Set(pb)
		}

		tb.shadow.transform = t

		if pb.Active {
			tb.shadow.velocity = v
			tb.shadow.physicsBody.Awake = awake
		}
	}
}
