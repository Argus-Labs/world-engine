package physics

import (
	"time"

	"github.com/argus-labs/world-engine/pkg/box2d"
	"github.com/argus-labs/world-engine/world"
)

// The accessors below let the tests of this package look at the Box2D world behind a Space. They
// are not part of the package: the world is rebuilt on every restore and dropped on every reset,
// so nothing outside the package may hold on to it or to an id from it.

// WorldOf returns the Box2D world behind s, or nil if it has none.
func WorldOf(s *Space) *box2d.World {
	return s.eng.world
}

// BodyOf returns the Box2D body of an entity, and whether it has one.
func BodyOf(s *Space, entity world.Entity) (box2d.BodyID, bool) {
	b := s.eng.bodies[entity]
	if b == nil || !b.live {
		return box2d.BodyID{}, false
	}

	return b.id, true
}

// ShapesOf returns a copy of the Box2D shape ids of an entity, indexed by collider slot. A chain
// slot holds the null id.
func ShapesOf(s *Space, entity world.Entity) ([]box2d.ShapeID, bool) {
	b := s.eng.bodies[entity]
	if b == nil || !b.live {
		return nil, false
	}

	return append([]box2d.ShapeID(nil), b.shapes...), true
}

// Rejected returns the validation error that keeps an entity out of the simulation, or "".
func Rejected(s *Space, entity world.Entity) string {
	if b := s.eng.bodies[entity]; b != nil {
		return b.rejected
	}

	return ""
}

// TrackedCount returns how many entities the space holds a record for, and how many of those
// have a body in Box2D.
func TrackedCount(s *Space) (int, int) {
	live := 0

	for _, b := range s.eng.order {
		if b.live {
			live++
		}
	}

	return len(s.eng.order), live
}

// ForceContactGather makes the next step list every touching pair again, whether or not Box2D
// reported a change. A run that calls it before every step is the oracle for the step's shortcut
// of not listing them when nothing was reported: the two must agree on everything.
func ForceContactGather(s *Space) {
	s.eng.contactsDirty = true
}

// StepLength exposes stepLength.
func StepLength(d time.Duration) float64 { return stepLength(d) }
