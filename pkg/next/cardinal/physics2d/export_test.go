package physics2d

import (
	"github.com/argus-labs/world-engine/pkg/box2d"
	"github.com/argus-labs/world-engine/pkg/next/cardinal"
)

// The accessors below let the tests of this package look at the Box2D world behind a Query. They
// are not part of the module: the world is a cache the shard may drop at any tick boundary, and
// when a command that built it is rejected, so nothing outside the module may hold on to it or to
// an id from it.

// WorldOf returns the Box2D world behind q, or nil if the shard dropped it and nothing has built
// a new one yet. It does not build one.
func WorldOf(q Query) *box2d.World {
	return q.Engine.Get().world
}

// Builds returns how many Box2D worlds the module behind q has built since the shard was built.
func Builds(q Query) int {
	return q.Engine.Get().builds
}

// BuildWorld builds the Box2D world behind q if the shard dropped it, as any query would.
func BuildWorld(q Query) *box2d.World {
	return q.world().world
}

// BodyOf returns the Box2D body of an entity, and whether it has one.
func BodyOf(q Query, entity cardinal.Entity) (box2d.BodyID, bool) {
	b := q.Engine.Get().bodies[entity]
	if b == nil || !b.live {
		return box2d.BodyID{}, false
	}

	return b.id, true
}

// ShapesOf returns a copy of the Box2D shape ids of an entity, indexed by collider slot. A chain
// slot holds the null id.
func ShapesOf(q Query, entity cardinal.Entity) ([]box2d.ShapeID, bool) {
	b := q.Engine.Get().bodies[entity]
	if b == nil || !b.live {
		return nil, false
	}

	return append([]box2d.ShapeID(nil), b.shapes...), true
}

// Rejected returns the validation error that keeps an entity out of the simulation, or "".
func Rejected(q Query, entity cardinal.Entity) string {
	if b := q.Engine.Get().bodies[entity]; b != nil {
		return b.rejected
	}

	return ""
}

// TrackedCount returns how many entities the module holds a record for, and how many of those
// have a body in Box2D.
func TrackedCount(q Query) (int, int) {
	e := q.Engine.Get()
	live := 0

	for _, b := range e.order {
		if b.live {
			live++
		}
	}

	return len(e.order), live
}

// ForceContactGather makes the next step list every touching pair again, whether or not Box2D
// reported a change. A run that calls it before every step is the oracle for the step's shortcut
// of not listing them when nothing was reported: the two must agree on everything.
func ForceContactGather(q Query) {
	q.Engine.Get().contactsDirty = true
}

// Rebuild drops the Box2D world behind q and builds a new one from the tables without stepping
// it: what an invalidation adds to the step that follows it, on its own. The benchmarks time it.
func Rebuild(q Query) {
	q.Engine.Get().Invalidate()
	q.world()
}

// StepLength exposes stepLength.
func StepLength(tick cardinal.Tick) float64 { return stepLength(tick) }
