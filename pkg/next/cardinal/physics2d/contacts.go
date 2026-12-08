package physics2d

import (
	"cmp"
	"slices"

	"github.com/argus-labs/world-engine/pkg/box2d"
	"github.com/argus-labs/world-engine/pkg/next/cardinal"
)

// ContactPair is one pair of shapes that are touching: a Begin has been sent for it and no End
// yet. A is the shape that sorts first by entity and then by shape index.
type ContactPair struct {
	EntityA cardinal.Entity
	ShapeA  int
	EntityB cardinal.Entity
	ShapeB  int
	// SensorA and SensorB say which of the two shapes is a sensor. If either is, the pair is a
	// trigger overlap; otherwise it is a contact.
	SensorA bool
	SensorB bool
	// FilterA and FilterB are the shapes' collision filters, kept so that an End can still carry
	// them when the shape is gone.
	FilterA ShapeFilter
	FilterB ShapeFilter
}

// Trigger reports whether the pair is a sensor overlap and not a contact.
func (p ContactPair) Trigger() bool { return p.SensorA || p.SensorB }

// ActiveContacts is the module's one piece of state of its own: every pair of shapes touching
// after the last step, in order of (EntityA, ShapeA, EntityB, ShapeB). The step sends a Begin for
// each pair that enters it and an End for each pair that leaves. It is state, and not something
// Box2D is asked for, because a Box2D world rebuilt from the tables reports every overlap as new.
type ActiveContacts struct {
	Pairs cardinal.List[ContactPair]
}

// Contact is what the four contact signals carry. The shapes are in the order of ContactPair.
type Contact struct {
	EntityA cardinal.Entity
	ShapeA  int
	EntityB cardinal.Entity
	ShapeB  int
	SensorA bool
	SensorB bool
	FilterA ShapeFilter
	FilterB ShapeFilter
	// Normal and Point are set when HasPoint is: on the Begin of a contact between two solid
	// shapes that has a contact point. Normal is the unit vector from shape A to shape B and Point
	// is a contact point, both in world space.
	Normal   Vec2
	Point    Vec2
	HasPoint bool
}

// Pair returns the pair the signal is about.
func (c Contact) Pair() ContactPair {
	return ContactPair{
		EntityA: c.EntityA, ShapeA: c.ShapeA, EntityB: c.EntityB, ShapeB: c.ShapeB,
		SensorA: c.SensorA, SensorB: c.SensorB, FilterA: c.FilterA, FilterB: c.FilterB,
	}
}

// Involves reports whether e is one of the two entities.
func (c Contact) Involves(e cardinal.Entity) bool { return c.EntityA == e || c.EntityB == e }

// Other returns the entity that is not e, and whether e is one of the two.
func (c Contact) Other(e cardinal.Entity) (cardinal.Entity, bool) {
	switch e {
	case c.EntityA:
		return c.EntityB, true
	case c.EntityB:
		return c.EntityA, true
	default:
		return 0, false
	}
}

// ContactBegin is sent in the tick two solid shapes start touching.
type ContactBegin struct{ Contact }

// ContactEnd is sent in the tick two solid shapes stop touching, which includes the tick after
// one of them is removed, disabled or replaced.
type ContactEnd struct{ Contact }

// TriggerBegin is sent in the tick a shape starts overlapping a sensor.
type TriggerBegin struct{ Contact }

// TriggerEnd is sent in the tick a shape stops overlapping a sensor.
type TriggerEnd struct{ Contact }

// liveContact is one touching pair as Box2D reports it after a step.
type liveContact struct {
	pair     ContactPair
	normal   Vec2
	point    Vec2
	hasPoint bool
}

func comparePairs(a, b ContactPair) int {
	return cmp.Or(
		cmp.Compare(a.EntityA, b.EntityA),
		cmp.Compare(a.ShapeA, b.ShapeA),
		cmp.Compare(a.EntityB, b.EntityB),
		cmp.Compare(a.ShapeB, b.ShapeB),
	)
}

// shapeRef is one end of a pair as Box2D names it.
type shapeRef struct {
	entity cardinal.Entity
	shape  int
	sensor bool
	filter ShapeFilter
}

func (e *engine) shapeRef(id box2d.ShapeID) shapeRef {
	entity, shape := e.shapeIdentity(id)
	filter := e.world.ShapeFilter(id)

	return shapeRef{
		entity: entity,
		shape:  shape,
		sensor: e.world.IsShapeSensor(id),
		filter: ShapeFilter{
			CategoryBits: filter.CategoryBits,
			MaskBits:     filter.MaskBits,
			GroupIndex:   int32(filter.GroupIndex), //nolint:gosec // G115: it was set from an int32.
		},
	}
}

// shapeIdentity resolves a Box2D shape to the entity and collider slot it was built from, which
// the rebuild and the sync store as user data.
func (e *engine) shapeIdentity(id box2d.ShapeID) (cardinal.Entity, int) {
	entity := cardinal.Entity(e.world.BodyUserData(e.world.ShapeBody(id)))
	//nolint:gosec // G115: the user data is a collider slot index.
	shape := int(e.world.ShapeUserData(id))

	return entity, shape
}

// makeLive orders the two ends of a pair. flipped is set when a and b changed places, in which
// case a normal from a to b points the other way.
func makeLive(a, b shapeRef) (liveContact, bool) {
	flipped := a.entity > b.entity || (a.entity == b.entity && a.shape > b.shape)
	if flipped {
		a, b = b, a
	}

	return liveContact{pair: ContactPair{
		EntityA: a.entity, ShapeA: a.shape, EntityB: b.entity, ShapeB: b.shape,
		SensorA: a.sensor, SensorB: b.sensor, FilterA: a.filter, FilterB: b.filter,
	}}, flipped
}

// gatherLive lists every pair Box2D holds as touching after the step that just ran: the touching
// contacts of every body and the overlaps of every sensor. The list is sorted and has one entry
// per pair of collider slots, however many Box2D shapes a chain slot was built into.
//
// A contact is listed under both of its bodies; it is taken from the one that owns its shape A.
// Asleep bodies keep their touching contacts, so a pile at rest stays in the list.
func (e *engine) gatherLive() []liveContact {
	live := e.live[:0]

	for _, b := range e.order {
		if !b.live {
			continue
		}

		live = e.appendBodyContacts(live, b)

		if b.sensors > 0 {
			live = e.appendSensorOverlaps(live, b)
		}
	}

	// Stable, so that of the several contacts one pair of slots can have, the one Box2D lists
	// first supplies the point. Box2D's order is a function of how its world was built, which is
	// all a restored run has to share with the live one.
	slices.SortStableFunc(live, func(a, b liveContact) int { return comparePairs(a.pair, b.pair) })
	live = slices.CompactFunc(live, func(a, b liveContact) bool { return comparePairs(a.pair, b.pair) == 0 })

	e.live = live

	return live
}

func (e *engine) appendBodyContacts(live []liveContact, b *body) []liveContact {
	capacity := e.world.BodyContactCapacity(b.id)
	if capacity == 0 {
		return live
	}

	if cap(e.contactBuf) < capacity {
		e.contactBuf = make([]box2d.ContactData, capacity)
	}

	buf := e.contactBuf[:capacity]
	n := e.world.BodyContactData(b.id, buf)

	for i := range n {
		cd := &buf[i]
		if e.world.ShapeBody(cd.ShapeIDA) != b.id {
			continue
		}

		lc, flipped := makeLive(e.shapeRef(cd.ShapeIDA), e.shapeRef(cd.ShapeIDB))

		if cd.Manifold.PointCount > 0 {
			normal := cd.Manifold.Normal
			if flipped {
				normal = box2d.Vec2{X: -normal.X, Y: -normal.Y}
			}

			lc.normal = Vec2{X: normal.X, Y: normal.Y}
			lc.point = Vec2{X: cd.Manifold.Points[0].ClipPoint.X, Y: cd.Manifold.Points[0].ClipPoint.Y}
			lc.hasPoint = true
		}

		live = append(live, lc)
	}

	return live
}

func (e *engine) appendSensorOverlaps(live []liveContact, b *body) []liveContact {
	for _, sensor := range b.shapes {
		if sensor.IsNull() || !e.world.IsShapeSensor(sensor) {
			continue
		}

		capacity := e.world.ShapeSensorCapacity(sensor)
		if capacity == 0 {
			continue
		}

		if cap(e.visitorBuf) < capacity {
			e.visitorBuf = make([]box2d.ShapeID, capacity)
		}

		buf := e.visitorBuf[:capacity]
		n := e.world.ShapeSensorData(sensor, buf)

		for _, visitor := range buf[:n] {
			if !e.world.IsShapeValid(visitor) {
				continue
			}

			lc, _ := makeLive(e.shapeRef(sensor), e.shapeRef(visitor))
			live = append(live, lc)
		}
	}

	return live
}

// contactSink is where the diff of a step's contacts goes.
type contactSink struct {
	contactBegin cardinal.Send[ContactBegin]
	contactEnd   cardinal.Send[ContactEnd]
	triggerBegin cardinal.Send[TriggerBegin]
	triggerEnd   cardinal.Send[TriggerEnd]
}

func (s contactSink) begin(lc liveContact) {
	c := contactOf(lc.pair)
	if lc.pair.Trigger() {
		s.triggerBegin.Send(TriggerBegin{Contact: c})
		return
	}

	c.Normal, c.Point, c.HasPoint = lc.normal, lc.point, lc.hasPoint
	s.contactBegin.Send(ContactBegin{Contact: c})
}

func (s contactSink) end(pair ContactPair) {
	if pair.Trigger() {
		s.triggerEnd.Send(TriggerEnd{Contact: contactOf(pair)})
		return
	}

	s.contactEnd.Send(ContactEnd{Contact: contactOf(pair)})
}

func contactOf(pair ContactPair) Contact {
	return Contact{
		EntityA: pair.EntityA, ShapeA: pair.ShapeA, EntityB: pair.EntityB, ShapeB: pair.ShapeB,
		SensorA: pair.SensorA, SensorB: pair.SensorB, FilterA: pair.FilterA, FilterB: pair.FilterB,
	}
}

// isCarried reports whether pair is carried. Both lists are in pair order and the caller asks in
// that order, so cursor only moves forward.
func (e *engine) isCarried(cursor *int, pair ContactPair) bool {
	c := *cursor
	for c < len(e.carried) && comparePairs(e.carried[c], pair) < 0 {
		c++
	}

	*cursor = c

	return c < len(e.carried) && comparePairs(e.carried[c], pair) == 0
}

// diffContacts compares the pairs touching now with the ones that were touching after the last
// step, sends a Begin for each new pair and an End for each one gone, and returns the new list
// and whether it differs from the old one. Both lists are sorted, so each signal stream comes out
// in pair order.
//
// A pair in both lists is the same pair even if its filters changed: that updates the list and
// sends nothing. If it changed between a contact and a trigger, the old one ends and the new one
// begins.
//
// A pair that was touching and that Box2D does not list is ended, unless it is carried: then
// Box2D did not look at it in this step, and it stays as it is (see carry.go).
//
// The returned list is scratch the next call reuses.
func (e *engine) diffContacts(
	prev cardinal.List[ContactPair], live []liveContact, sink contactSink,
) ([]ContactPair, bool) {
	next := e.next[:0]
	changed := false
	i, c := 0, 0

	for _, old := range prev.All() {
		for i < len(live) && comparePairs(live[i].pair, old) < 0 {
			sink.begin(live[i])

			next = append(next, live[i].pair)
			changed = true
			i++
		}

		if i == len(live) || comparePairs(live[i].pair, old) != 0 {
			if e.isCarried(&c, old) {
				next = append(next, old)
				continue
			}

			sink.end(old)

			changed = true

			continue
		}

		if live[i].pair != old {
			changed = true

			if live[i].pair.Trigger() != old.Trigger() {
				sink.end(old)
				sink.begin(live[i])
			}
		}

		next = append(next, live[i].pair)
		i++
	}

	for ; i < len(live); i++ {
		sink.begin(live[i])

		next = append(next, live[i].pair)
		changed = true
	}

	e.next = next

	return next, changed
}
