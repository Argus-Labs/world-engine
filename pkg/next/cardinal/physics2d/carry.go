package physics2d

import (
	"github.com/argus-labs/world-engine/pkg/next/cardinal"
)

// Carried pairs are how a pile that was asleep stays asleep, and stays in one piece, through a
// rebuild.
//
// A rebuild creates a sleeping body asleep. Box2D does not look at a contact between two bodies
// that are asleep, so in the rebuilt world the shapes of a sleeping pile are not touching as far
// as Box2D knows, and it has forgotten that they went to sleep as one island. Left at that, the
// step would report every pair in the pile as ended, and a box would hang in the air when what it
// rests on is taken away.
//
// So the step carries those pairs itself. A carried pair is a pair of solid shapes that the
// tables list as touching and whose bodies were both asleep when the step began, at least one of
// them dynamic. It stays in the list of touching pairs, with no signal, for as long as that
// holds: Box2D gives no verdict on it, and none is invented. And before each step, what Box2D
// would have done through the pile's island is done by hand over the carried pairs: when one body
// of a pair is awake, or gone, or changed in a way that makes Box2D wake its neighbours, the
// other is woken. A woken pair is Box2D's again: it is looked at in that step, found touching,
// and stays in the list without a second Begin, or found apart and ended.
//
// In a world that has not been rebuilt, Box2D keeps the touching contacts of sleeping bodies, so
// nothing is carried.

// disturb marks a body the sync did something to that makes Box2D wake what touches it: a change
// of body type, a shape destroyed, a filter changed.
func (e *engine) disturb(b *body) {
	if b.disturbed {
		return
	}

	b.disturbed = true
	e.disturbed = append(e.disturbed, b)
	e.touched = e.touched || b.carried
}

// dormant reports whether a record is a body Box2D is not simulating that nothing was done to
// this tick: live, enabled, asleep or static, and not disturbed.
func (e *engine) dormant(b *body) bool {
	return b != nil && b.live && b.def.Active && !b.disturbed && !e.world.IsBodyAwake(b.id)
}

// rouses reports whether what happened to one body of a carried pair wakes the other: it is
// gone or disabled, it was disturbed, or it is a dynamic body that is awake. A kinematic body
// that is awake wakes nothing by being so, as in Box2D, where it is in no island.
func (e *engine) rouses(b *body) bool {
	if b == nil || !b.live || !b.def.Active || b.disturbed {
		return true
	}

	return b.def.BodyType == BodyTypeDynamic && e.world.IsBodyAwake(b.id)
}

// wakeAcross wakes either body of a pair that the other rouses, and reports whether it woke one.
func (e *engine) wakeAcross(p *ContactPair) bool {
	a, b := e.bodies[p.EntityA], e.bodies[p.EntityB]
	woke := false

	if e.dormant(b) && b.def.BodyType != BodyTypeStatic && e.rouses(a) {
		e.world.SetBodyAwake(b.id, true)

		woke = true
	}

	if e.dormant(a) && a.def.BodyType != BodyTypeStatic && e.rouses(b) {
		e.world.SetBodyAwake(a.id, true)

		woke = true
	}

	return woke
}

// carriable reports whether Box2D will give no verdict on a pair in the step about to run: both
// bodies are dormant, and the two shapes are still there. Two bodies of which neither is dynamic
// do not collide at all, so such a pair is not carried: it has ended.
func (e *engine) carriable(p *ContactPair) bool {
	a, b := e.bodies[p.EntityA], e.bodies[p.EntityB]
	if !e.dormant(a) || !e.dormant(b) {
		return false
	}

	if a.def.BodyType != BodyTypeDynamic && b.def.BodyType != BodyTypeDynamic {
		return false
	}

	return p.ShapeA < len(a.shapes) && p.ShapeB < len(b.shapes)
}

// settle runs before each step, after the tables have been applied. On the first step of a
// rebuilt world it starts from every solid pair the tables list as touching; after that, from
// the pairs carried so far. It wakes what has to wake, to a fixed point, and keeps the pairs that
// are still to be carried through the step.
//
// The wakes are made in pair order, forwards then backwards, and the list is state: the order of
// Box2D's awake set, which decides the order it solves in, comes out the same in every run.
func (e *engine) settle(persisted cardinal.List[ContactPair]) {
	if e.fresh {
		e.fresh = false
		e.touched = true
		e.carried = e.carried[:0]

		for _, p := range persisted.All() {
			if !p.Trigger() {
				e.carried = append(e.carried, p)
			}
		}
	}

	if e.touched && len(e.carried) > 0 {
		e.propagate()
	}

	e.touched = false

	for _, b := range e.disturbed {
		b.disturbed = false
	}

	clear(e.disturbed)
	e.disturbed = e.disturbed[:0]
}

func (e *engine) propagate() {
	for woke := true; woke; {
		woke = false

		for i := range e.carried {
			woke = e.wakeAcross(&e.carried[i]) || woke
		}

		for i := len(e.carried) - 1; i >= 0; i-- {
			woke = e.wakeAcross(&e.carried[i]) || woke
		}
	}

	for i := range e.carried {
		p := &e.carried[i]
		if b := e.bodies[p.EntityA]; b != nil {
			b.carried = false
		}

		if b := e.bodies[p.EntityB]; b != nil {
			b.carried = false
		}
	}

	kept := e.carried[:0]

	for i := range e.carried {
		p := e.carried[i]
		if !e.carriable(&p) {
			continue
		}

		e.bodies[p.EntityA].carried = true
		e.bodies[p.EntityB].carried = true
		kept = append(kept, p)
	}

	// A pair that is carried no longer is one Box2D gives its verdict on in the step about to
	// run, and the verdict may be that the shapes are apart, which Box2D does not report for a
	// contact it never saw touching. So the step has to list the touching pairs again.
	if len(kept) != len(e.carried) {
		e.contactsDirty = true
	}

	e.carried = kept
}
