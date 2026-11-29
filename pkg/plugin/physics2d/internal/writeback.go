package internal

import (
	"github.com/argus-labs/world-engine/pkg/box2d"
	"github.com/argus-labs/world-engine/pkg/cardinal"
	"github.com/argus-labs/world-engine/pkg/plugin/physics2d/component"
)

// WritebackEntry holds the entity ID and direct mutable component pointers needed to write Box2D
// results back to ECS storage without any per-entity registry lookup or Set barrier.
type WritebackEntry struct {
	ID        cardinal.EntityID
	Transform *component.Transform2D
	Velocity  *component.Velocity2D
	Body      *component.PhysicsBody2D
}

// WritebackFromStepResults reads post-step positions, rotations, velocities, and awake state
// from the Box2D world and writes them directly into the corresponding ECS Transform2D, Velocity2D,
// and PhysicsBody2D components. It also updates the shadow state so the next ReconcileFromECS
// tick sees no diff for these values.
//
// Iteration is driven by entries (ECS iteration order, EntityID-sorted), never by the
// runtime's Go maps, so the write order is deterministic.
//
// Writeback applies to dynamic and kinematic bodies only. Static bodies never move.
// Manual bodies (ECS BodyTypeManual) are skipped because ECS/gameplay code owns their
// position. Since both BodyTypeKinematic and BodyTypeManual map to Box2D kinematic bodies,
// the ECS body type is checked rather than the Box2D body type.
//
// Entities whose reconcile failed in the most recent pass are also skipped, so their pending
// ECS edits survive for the next reconcile attempt.
//
// Awake is mirrored back on change so the component tracks solver sleep state instead of
// freezing at its creation value. Disabled bodies are skipped: IsBodyAwake reads false for
// them, which is disablement, not sleep.
func (rt *Runtime) WritebackFromStepResults(entries []WritebackEntry) {
	if rt.World == nil {
		return
	}

	for i := range entries {
		e := &entries[i]
		id := e.ID

		bodyID, ok := rt.Bodies[id]
		if !ok {
			continue
		}

		if _, failed := rt.reconcileFailed[id]; failed {
			continue
		}

		pb := e.Body
		if pb.BodyType == component.BodyTypeStatic || pb.BodyType == component.BodyTypeManual {
			continue
		}

		pos := rt.World.BodyPosition(bodyID)
		angle := box2d.RotGetAngle(rt.World.BodyRotation(bodyID))
		lv := rt.World.BodyLinearVelocity(bodyID)
		av := rt.World.BodyAngularVelocity(bodyID)
		awake := rt.World.IsBodyAwake(bodyID)

		t := component.Transform2D{
			Position: component.Vec2{X: pos.X, Y: pos.Y},
			Rotation: angle,
		}
		v := component.Velocity2D{
			Linear:  component.Vec2{X: lv.X, Y: lv.Y},
			Angular: av,
		}

		*e.Transform = t
		*e.Velocity = v

		if pb.Active && pb.Awake != awake {
			pb.Awake = awake
		}

		// Update shadow so ReconcileFromECS sees no diff for these fields next tick.
		if shadow, exists := rt.Shadow[id]; exists {
			shadow.Transform = t
			shadow.Velocity = v

			if pb.Active {
				shadow.PhysicsBody.Awake = awake
			}

			rt.Shadow[id] = shadow
		}
	}
}
