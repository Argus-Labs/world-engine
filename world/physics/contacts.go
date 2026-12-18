package physics

import (
	"cmp"
	"slices"

	"github.com/argus-labs/world-engine/pkg/box2d"
	"github.com/argus-labs/world-engine/world"
)

// ContactPair is one pair of shapes that are touching: a Begin has been sent for it and no End
// yet. A is the shape that sorts first by entity and then by shape index.
type ContactPair struct {
	EntityA world.Entity
	ShapeA  int
	EntityB world.Entity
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

// ActiveContacts is the space's one piece of state of its own: every pair of shapes touching
// after the last step, in order of (EntityA, ShapeA, EntityB, ShapeB). The step reports a begin
// for each pair that enters it and an end for each pair that leaves. It is state, and not
// something Box2D is asked for, because a Box2D world built by a restore reports every overlap as
// new: kept in a snapshot, it stops a restore from beginning a contact twice.
type ActiveContacts struct {
	Pairs []ContactPair
}

// Contact is one contact or trigger begin or end, as Space.Step reports it. The shapes are in the
// order of ContactPair.
type Contact struct {
	EntityA world.Entity
	ShapeA  int
	EntityB world.Entity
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
func (c Contact) Involves(e world.Entity) bool { return c.EntityA == e || c.EntityB == e }

// Other returns the entity that is not e, and whether e is one of the two.
func (c Contact) Other(e world.Entity) (world.Entity, bool) {
	switch e {
	case c.EntityA:
		return c.EntityB, true
	case c.EntityB:
		return c.EntityA, true
	default:
		return 0, false
	}
}

// Contacts is what one Space.Step reports: the pairs that began and ended touching in it. Each
// list is in pair order, the lower entity first in each pair. Solid shapes make contacts; a pair
// in which either shape is a sensor makes a trigger. An end includes the step after one of the
// shapes is removed, disabled or replaced.
//
// The slices belong to the space and are reused by the next Step: copy what has to outlive it.
type Contacts struct {
	Begin        []Contact
	End          []Contact
	TriggerBegin []Contact
	TriggerEnd   []Contact
}

// Empty reports whether nothing began or ended.
func (c *Contacts) Empty() bool {
	return len(c.Begin) == 0 && len(c.End) == 0 && len(c.TriggerBegin) == 0 && len(c.TriggerEnd) == 0
}

func (c *Contacts) clear() {
	clear(c.Begin)
	clear(c.End)
	clear(c.TriggerBegin)
	clear(c.TriggerEnd)
	c.Begin, c.End, c.TriggerBegin, c.TriggerEnd = c.Begin[:0], c.End[:0], c.TriggerBegin[:0], c.TriggerEnd[:0]
}

func (c *Contacts) begin(lc liveContact) {
	ct := contactOf(lc.pair)
	if lc.pair.Trigger() {
		c.TriggerBegin = append(c.TriggerBegin, ct)
		return
	}

	ct.Normal, ct.Point, ct.HasPoint = lc.normal, lc.point, lc.hasPoint
	c.Begin = append(c.Begin, ct)
}

func (c *Contacts) end(pair ContactPair) {
	if pair.Trigger() {
		c.TriggerEnd = append(c.TriggerEnd, contactOf(pair))
		return
	}

	c.End = append(c.End, contactOf(pair))
}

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
	entity world.Entity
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
// the sync stores as user data.
func (e *engine) shapeIdentity(id box2d.ShapeID) (world.Entity, int) {
	entity := world.Entity(e.world.BodyUserData(e.world.ShapeBody(id)))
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
	// first supplies the point.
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

func contactOf(pair ContactPair) Contact {
	return Contact{
		EntityA: pair.EntityA, ShapeA: pair.ShapeA, EntityB: pair.EntityB, ShapeB: pair.ShapeB,
		SensorA: pair.SensorA, SensorB: pair.SensorB, FilterA: pair.FilterA, FilterB: pair.FilterB,
	}
}

// diffContacts compares the pairs touching now with the ones that were touching after the last
// step, reports a begin for each new pair and an end for each one gone into out, and returns the
// new list and whether it differs from the old one. Both lists are sorted, so out comes out in
// pair order.
//
// A pair in both lists is the same pair even if its filters changed: that updates the list and
// reports nothing. If it changed between a contact and a trigger, the old one ends and the new
// one begins.
func diffContacts(prev []ContactPair, live []liveContact, out *Contacts) ([]ContactPair, bool) {
	next := make([]ContactPair, 0, len(live))
	changed := false
	i := 0

	for _, old := range prev {
		for i < len(live) && comparePairs(live[i].pair, old) < 0 {
			out.begin(live[i])

			next = append(next, live[i].pair)
			changed = true
			i++
		}

		if i == len(live) || comparePairs(live[i].pair, old) != 0 {
			out.end(old)

			changed = true

			continue
		}

		if live[i].pair != old {
			changed = true

			if live[i].pair.Trigger() != old.Trigger() {
				out.end(old)
				out.begin(live[i])
			}
		}

		next = append(next, live[i].pair)
		i++
	}

	for ; i < len(live); i++ {
		out.begin(live[i])

		next = append(next, live[i].pair)
		changed = true
	}

	return next, changed
}
