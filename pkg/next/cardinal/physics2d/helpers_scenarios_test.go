package physics2d_test

import (
	"github.com/argus-labs/world-engine/pkg/box2d"
	"github.com/argus-labs/world-engine/pkg/next/cardinal"
	physics "github.com/argus-labs/world-engine/pkg/next/cardinal/physics2d"
)

// scenarioWorldDropped reports whether the module holds no Box2D world right now: the shard
// dropped it and neither a step nor a query has built a new one. Asking does not build one.
func scenarioWorldDropped(h *worldHelper) bool {
	h.t.Helper()

	return queryBoth(h, func(q physics.Query) bool { return physics.WorldOf(q) == nil })
}

// scenarioBodyState reports whether an entity has a body in Box2D and, if the module refused to
// give it one, the validation error it was refused for. It does not build a world.
func scenarioBodyState(h *worldHelper, id cardinal.Entity) (bool, string) {
	h.t.Helper()

	type answer struct {
		hasBody  bool
		rejected string
	}

	got := queryBoth(h, func(q physics.Query) answer {
		_, hasBody := physics.BodyOf(q, id)

		return answer{hasBody: hasBody, rejected: physics.Rejected(q, id)}
	})

	return got.hasBody, got.rejected
}

// scenarioBox2DRot returns the rotation Box2D holds for an entity's body, and whether the entity
// has a body. It does not build a world.
func scenarioBox2DRot(h *worldHelper, id cardinal.Entity) (box2d.Rot, bool) {
	h.t.Helper()

	type answer struct {
		rot box2d.Rot
		ok  bool
	}

	got := queryBoth(h, func(q physics.Query) answer {
		world := physics.WorldOf(q)
		if world == nil {
			return answer{}
		}

		bodyID, ok := physics.BodyOf(q, id)
		if !ok {
			return answer{}
		}

		return answer{rot: world.BodyRotation(bodyID), ok: true}
	})

	return got.rot, got.ok
}

// scenarioSensorSide reports whether the shape of entity id in a logged signal is a sensor. It is
// false for an entity the signal is not about. A payload orders its two shapes by entity, so
// which side is the sensor has to be read from it.
func scenarioSensorSide(e loggedEvent, id cardinal.Entity) bool {
	switch id {
	case e.payload.EntityA:
		return e.payload.SensorA
	case e.payload.EntityB:
		return e.payload.SensorB
	default:
		return false
	}
}

// scenarioHasPair reports whether pairs holds a pair between the two entities, in either order.
func scenarioHasPair(pairs []physics.ContactPair, a, b cardinal.Entity) bool {
	for _, p := range pairs {
		if (p.EntityA == a && p.EntityB == b) || (p.EntityA == b && p.EntityB == a) {
			return true
		}
	}

	return false
}
