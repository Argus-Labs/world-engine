package internal

import (
	"cmp"
	"slices"

	"github.com/argus-labs/world-engine/pkg/box2d"
	"github.com/argus-labs/world-engine/pkg/cardinal"
	"github.com/argus-labs/world-engine/pkg/immutable"
	"github.com/argus-labs/world-engine/pkg/plugin/physics2d/component"
	"github.com/argus-labs/world-engine/pkg/plugin/physics2d/event"
)

// contactLifecycleKind distinguishes BeginContact vs EndContact.
type contactLifecycleKind uint8

const (
	contactLifecycleBegin contactLifecycleKind = iota
	contactLifecycleEnd
)

// contactEvent is an internal contact record used when emitting step events, sorting synthesized
// reconcile ends, and sorting post-rebuild diff events.
type contactEvent struct {
	kind        contactLifecycleKind
	filterA     event.FixtureFilterBits
	filterB     event.FixtureFilterBits
	entityA     cardinal.EntityID
	entityB     cardinal.EntityID
	shapeIndexA int
	shapeIndexB int
	isSensor    bool
	normal      component.Vec2
	normalValid bool
	point       component.Vec2
	pointValid  bool
}

// stepAndFlush advances Box2D by one tick, emits contact/trigger system events directly onto w,
// and writes ActiveContacts back to singleton when modified.
//
// On the first step after a rebuild (needsRebuildDiff is true), activeContacts is loaded from the
// persisted ECS singleton, bodies in that baseline are woken in sorted EntityID order, and the
// step diffs live contacts against the persisted baseline instead of draining Box2D's raw events.
//
// On normal ticks, events emit directly in deterministic order:
// [sorted pendingEndEvents, contact begins, contact ends, sensor begins, sensor ends].
// After flushing step events, sustained overlaps are refreshed from live contacts so filter bits
// stay aligned if filters change while a pair remains touching.
func (rt *Runtime) stepAndFlush(w *cardinal.World, singleton cardinal.Entity) {
	if rt.world == nil {
		return
	}

	if rt.needsRebuildDiff {
		rt.loadActiveContactsFromComponent(singleton.Get[component.ActiveContacts]())
		// The post-rebuild diff re-derives every ended pair from the persisted baseline, so drop
		// any ends synthesized during reconcile before this first step.
		rt.pendingEndEvents = rt.pendingEndEvents[:0]
	}

	rebuildDiff := rt.stepWorld()
	if rebuildDiff {
		if rt.diffActiveContactsAfterRebuild(w) {
			singleton.Set(rt.activeContactsToComponent())
		}

		return
	}

	dirty := rt.flushStepContacts(w)
	if rt.refreshActiveContactsFromLive() {
		dirty = true
	}

	if dirty {
		singleton.Set(rt.activeContactsToComponent())
	}
}

// stepWorld advances Box2D by fixedDT with subStepCount sub-steps. On the first step after a
// rebuild it wakes every body in activeContacts (in EntityID order), clears needsRebuildDiff,
// and returns true.
func (rt *Runtime) stepWorld() bool {
	if rt.world == nil {
		return false
	}

	rebuildDiff := rt.needsRebuildDiff
	if rebuildDiff {
		rt.wakePersistedContactEntities()
		rt.needsRebuildDiff = false
	}

	rt.world.Step(rt.fixedDT, rt.subStepCount)

	return rebuildDiff
}

// wakePersistedContactEntities wakes, on the first step after a rebuild, every body listed as
// touching in the persisted ActiveContacts baseline. Box2D never narrow-phases sleeping bodies,
// so restored sleepers would otherwise look gone to the post-step diff and emit spurious Ends.
//
// Wake order is sorted by EntityID, never map order: waking appends each restored sleeper to the
// awake set at the next free localIndex, which fixes move-array order, contact creation order,
// and constraint colouring. Sorting guarantees bit-for-bit determinism across repeated restores.
func (rt *Runtime) wakePersistedContactEntities() {
	if len(rt.activeContacts) == 0 {
		return
	}

	ids := rt.wakeOrderScratch[:0]
	for key := range rt.activeContacts {
		ids = append(ids, key.entityA, key.entityB)
	}

	slices.SortFunc(ids, cmp.Compare)

	ids = slices.Compact(ids)
	for _, id := range ids {
		if tb, ok := rt.bodies[id]; ok {
			rt.world.SetBodyAwake(tb.bodyID, true)
		}
	}

	rt.wakeOrderScratch = ids
}

// flushStepContacts emits synthesized reconcile ends followed directly by Box2D's contact and
// sensor events in order [sorted pendingEndEvents, contact begins, contact ends, sensor begins,
// sensor ends], updating rt.activeContacts as it goes. Reports whether activeContacts changed.
func (rt *Runtime) flushStepContacts(w *cardinal.World) bool {
	if rt.activeContacts == nil {
		rt.activeContacts = make(map[contactPairKey]contactPairInfo)
	}

	dirty := false

	// Ends synthesized while reconciling (bodies or fixtures destroyed while touching) happened
	// before this step, so they lead. Sort so map iteration order never leaks into event order.
	if len(rt.pendingEndEvents) > 0 {
		dirty = true

		slices.SortFunc(rt.pendingEndEvents, compareContactEvent)

		for _, ev := range rt.pendingEndEvents {
			emitContactEvent(w, ev)
		}

		rt.pendingEndEvents = rt.pendingEndEvents[:0]
	}

	bw := rt.world
	contacts := bw.ContactEvents()
	sensors := bw.SensorEvents()

	for i := range contacts.BeginEvents {
		ev := &contacts.BeginEvents[i]

		ce := rt.makeShapeContactEvent(contactLifecycleBegin, ev.ShapeIDA, ev.ShapeIDB)
		if bw.IsContactValid(ev.ContactID) {
			cd := bw.ContactData(ev.ContactID)
			applyManifold(&ce, &cd.Manifold)
		}

		rt.recordAndEmit(w, ce)

		dirty = true
	}

	// End events may reference shapes already destroyed during reconcile; skip unresolvable pairs
	// (their synthetic End was already queued by pruneActiveContactsInvolvingEntity).
	for i := range contacts.EndEvents {
		ev := &contacts.EndEvents[i]
		if !bw.IsShapeValid(ev.ShapeIDA) || !bw.IsShapeValid(ev.ShapeIDB) {
			continue
		}

		rt.recordAndEmit(w, rt.makeShapeContactEvent(contactLifecycleEnd, ev.ShapeIDA, ev.ShapeIDB))

		dirty = true
	}

	for i := range sensors.BeginEvents {
		ev := &sensors.BeginEvents[i]
		rt.recordAndEmit(w, rt.makeShapeContactEvent(contactLifecycleBegin, ev.SensorShapeID, ev.VisitorShapeID))

		dirty = true
	}

	for i := range sensors.EndEvents {
		ev := &sensors.EndEvents[i]
		if !bw.IsShapeValid(ev.SensorShapeID) || !bw.IsShapeValid(ev.VisitorShapeID) {
			continue
		}

		rt.recordAndEmit(w, rt.makeShapeContactEvent(contactLifecycleEnd, ev.SensorShapeID, ev.VisitorShapeID))

		dirty = true
	}

	return dirty
}

// recordAndEmit updates activeContacts for ce and emits the corresponding Cardinal system event.
func (rt *Runtime) recordAndEmit(w *cardinal.World, ce contactEvent) {
	key := normalizeContactPairKey(ce.entityA, ce.shapeIndexA, ce.entityB, ce.shapeIndexB)
	switch ce.kind {
	case contactLifecycleBegin:
		rt.activeContacts[key] = contactInfoFromEvent(ce, key)
	case contactLifecycleEnd:
		delete(rt.activeContacts, key)
	}

	emitContactEvent(w, ce)
}

// diffActiveContactsAfterRebuild walks the live contact list and diffs against the persisted
// activeContacts map, emitting Begin for new overlaps and End for contacts that no longer exist.
// Events are sorted for deterministic ordering. Reports whether activeContacts changed.
//
// Sensor (trigger) pairs are checked against the re-derived live sensor overlap set, not just
// the solid contact list (see gatherLiveSensorOverlapsInto). A persisted pair is treated as gone
// only when it is in neither live set, so a sustained sensor overlap is not mistaken for an ended
// one (Box2D sensors never create contacts, so sensor pairs are structurally absent from the
// solid contact list). New sensor overlaps that began during the suppressed step are intentionally
// not emitted as Begins, matching the build-time suppression of co-located overlaps.
func (rt *Runtime) diffActiveContactsAfterRebuild(w *cardinal.World) bool {
	liveContacts := rt.liveContacts()
	rt.gatherLiveContactsInto(liveContacts)

	// Sensor pairs never appear in liveContacts (see gatherLiveSensorOverlapsInto), so the End
	// loop checks persisted pairs against this re-derived set as well.
	liveSensorOverlaps := make(map[contactPairKey]struct{})
	rt.gatherLiveSensorOverlapsInto(liveSensorOverlaps)

	var (
		events []contactEvent
		dirty  bool
	)

	// New overlaps: in live (solid) but not in persisted map -> Begin.
	for key, info := range liveContacts {
		if _, exists := rt.activeContacts[key]; !exists {
			events = append(events, makeContactEvent(contactLifecycleBegin, key, info))
			rt.activeContacts[key] = info
			dirty = true
		}
	}

	// Gone overlaps: in persisted map but in neither live set -> End. A pair persisted as sensor
	// but rebuilt solid re-enters liveContacts, so it is retained here and the next refresh flips
	// its isSensor flag; only a pair absent from both sets is genuinely gone.
	for key, info := range rt.activeContacts {
		if _, inSolid := liveContacts[key]; inSolid {
			continue
		}

		if _, inSensor := liveSensorOverlaps[key]; inSensor {
			continue
		}

		events = append(events, makeContactEvent(contactLifecycleEnd, key, info))
		delete(rt.activeContacts, key)

		dirty = true
	}

	slices.SortFunc(events, compareContactEvent)

	for _, ev := range events {
		emitContactEvent(w, ev)
	}

	return dirty
}

// pruneActiveContactsInvolvingEntity removes every active-contact key referencing entityID and
// queues a synthesized End event for each. Box2D end-touch events for destroyed shapes cannot be
// resolved once drained, so synthesizing Ends from the persisted metadata ensures consumers that
// latch state on Begin still receive a matching End.
func (rt *Runtime) pruneActiveContactsInvolvingEntity(entityID cardinal.EntityID) {
	if len(rt.activeContacts) == 0 {
		return
	}

	for k, info := range rt.activeContacts {
		if k.entityA == entityID || k.entityB == entityID {
			rt.pendingEndEvents = append(rt.pendingEndEvents, makeContactEvent(contactLifecycleEnd, k, info))
			delete(rt.activeContacts, k)
		}
	}
}

// loadActiveContactsFromComponent populates the in-memory working map from the persisted ECS
// component.
func (rt *Runtime) loadActiveContactsFromComponent(ac component.ActiveContacts) {
	rt.activeContacts = make(map[contactPairKey]contactPairInfo, ac.Pairs.Len())
	for p := range ac.Pairs.Values() {
		key := contactPairKey{
			entityA:     p.EntityA,
			shapeIndexA: p.ShapeIndexA,
			entityB:     p.EntityB,
			shapeIndexB: p.ShapeIndexB,
		}
		rt.activeContacts[key] = contactPairInfo{
			isSensor: p.IsSensor,
			filterA: event.FixtureFilterBits{
				CategoryBits: p.FilterACategoryBits,
				MaskBits:     p.FilterAMaskBits,
				GroupIndex:   p.FilterAGroupIndex,
			},
			filterB: event.FixtureFilterBits{
				CategoryBits: p.FilterBCategoryBits,
				MaskBits:     p.FilterBMaskBits,
				GroupIndex:   p.FilterBGroupIndex,
			},
		}
	}
}

// activeContactsToComponent converts the working map to the ECS component format (sorted slice
// for deterministic snapshots).
func (rt *Runtime) activeContactsToComponent() component.ActiveContacts {
	if rt.activeContacts == nil {
		return component.ActiveContacts{}
	}

	pairs := make([]component.ContactPairEntry, 0, len(rt.activeContacts))
	for key, info := range rt.activeContacts {
		pairs = append(pairs, component.ContactPairEntry{
			EntityA:             key.entityA,
			ShapeIndexA:         key.shapeIndexA,
			EntityB:             key.entityB,
			ShapeIndexB:         key.shapeIndexB,
			IsSensor:            info.isSensor,
			FilterACategoryBits: info.filterA.CategoryBits,
			FilterAMaskBits:     info.filterA.MaskBits,
			FilterAGroupIndex:   info.filterA.GroupIndex,
			FilterBCategoryBits: info.filterB.CategoryBits,
			FilterBMaskBits:     info.filterB.MaskBits,
			FilterBGroupIndex:   info.filterB.GroupIndex,
		})
	}

	slices.SortFunc(pairs, func(a, b component.ContactPairEntry) int {
		return compareContactPairEndpoints(
			a.EntityA, a.ShapeIndexA, a.EntityB, a.ShapeIndexB,
			b.EntityA, b.ShapeIndexA, b.EntityB, b.ShapeIndexB,
		)
	})

	return component.ActiveContacts{Pairs: immutable.SliceOf(pairs...)}
}

// gatherLiveContactsInto fills dst (cleared first) with the currently touching contact pairs by
// walking every tracked body and reading its touching contact data from the world. Pairs are
// normalized and deduplicated because Box2D reports each contact from both endpoints.
//
// Body iteration order is rt.bodies map order, which is deliberate: World.BodyContactData fills
// ShapeIDA/ShapeIDB and the manifold from the contact record itself, so both endpoints produce a
// byte-identical contactPairInfo, and every consumer is order-free (keyed lookup or total sort).
func (rt *Runtime) gatherLiveContactsInto(dst map[contactPairKey]contactPairInfo) {
	clear(dst)

	bw := rt.world

	rt.beginContactGather()

	buf := rt.contactDataScratch
	for _, tb := range rt.bodies {
		capacity := bw.BodyContactCapacity(tb.bodyID)
		if capacity == 0 {
			continue
		}

		if cap(buf) < capacity {
			buf = make([]box2d.ContactData, capacity)
		}

		n := bw.BodyContactData(tb.bodyID, buf[:capacity])
		rt.collectBodyContacts(buf[:n], dst)
	}

	rt.contactDataScratch = buf
}

// liveContacts returns the reusable live-contacts gather map.
func (rt *Runtime) liveContacts() map[contactPairKey]contactPairInfo {
	if rt.liveContactsScratch == nil {
		rt.liveContactsScratch = make(map[contactPairKey]contactPairInfo)
	}

	return rt.liveContactsScratch
}

// gatherLiveSensorOverlapsInto fills dst (cleared first) with the currently overlapping sensor
// pairs by walking every tracked sensor shape's live overlap list (World.ShapeSensorData).
//
// Box2D sensors never create contacts (the broad-phase short-circuits sensor pairs and
// createContact asserts neither shape is a sensor), so sensor pairs are structurally absent from
// the solid contact list that gatherLiveContactsInto fills. diffActiveContactsAfterRebuild
// gathers them separately and treats a persisted pair as gone only when it is in neither live
// set, so a sustained overlap is not mistaken for an ended one.
//
// Only the pair key is recorded: the End loop checks existence and the emitted event reuses the
// persisted contactPairInfo. Solid and sensor pairs occupy disjoint keys (a pair is either solid
// or sensor, never both), and pairs gathered from both sensors (both shapes are sensors) collapse
// to a single entry via the normalized map key, mirroring the dedup-by-key path in
// collectBodyContacts.
func (rt *Runtime) gatherLiveSensorOverlapsInto(dst map[contactPairKey]struct{}) {
	clear(dst)

	var visitorBuf []box2d.ShapeID

	for _, tb := range rt.bodies {
		for _, sensorID := range tb.shapes {
			// Chain slots hold a null ShapeID; ShapeSensorData would index a freed slot.
			if sensorID.IsNull() {
				continue
			}

			visitorBuf = rt.collectSensorVisitors(sensorID, dst, visitorBuf)
		}
	}
}

// collectSensorVisitors records one sensor shape's current overlap list into dst. Skips destroyed
// visitor shapes so the pair is treated as gone (and a TriggerEnd is synthesized) rather than
// resolved to a freed shape slot. Pairs already recorded (e.g. when both shapes are sensors)
// collapse to a single entry via the normalized map key. visitorBuf is reused across sensors.
func (rt *Runtime) collectSensorVisitors(
	sensorID box2d.ShapeID,
	dst map[contactPairKey]struct{},
	visitorBuf []box2d.ShapeID,
) []box2d.ShapeID {
	bw := rt.world

	capacity := bw.ShapeSensorCapacity(sensorID)
	if capacity == 0 {
		return visitorBuf
	}

	if cap(visitorBuf) < capacity {
		visitorBuf = make([]box2d.ShapeID, capacity)
	}

	n := bw.ShapeSensorData(sensorID, visitorBuf[:capacity])

	sensorEntity, sensorShapeIndex := rt.shapeIdentity(sensorID)

	for i := range n {
		visitorID := visitorBuf[i]
		// overlaps2 may carry a destroyed visitor shape (see World.ShapeSensorData).
		if !bw.IsShapeValid(visitorID) {
			continue
		}

		visitorEntity, visitorShapeIndex := rt.shapeIdentity(visitorID)

		key := normalizeContactPairKey(sensorEntity, sensorShapeIndex, visitorEntity, visitorShapeIndex)
		if _, seen := dst[key]; seen {
			continue
		}

		dst[key] = struct{}{}
	}

	return visitorBuf
}

// beginContactGather advances the epoch stamp used by markContactSeen.
func (rt *Runtime) beginContactGather() {
	rt.gatherEpoch++
	if rt.gatherEpoch == 0 {
		clear(rt.seenContactsScratch)
		rt.gatherEpoch = 1
	}
}

// markContactSeen reports whether id was already folded into the current gather and stamps it if
// not, discarding the second endpoint before it pays for two shapeIdentity resolutions.
func (rt *Runtime) markContactSeen(id box2d.ContactID) bool {
	index := int(box2d.PackContactID(id)[0])
	if index >= len(rt.seenContactsScratch) {
		rt.seenContactsScratch = append(rt.seenContactsScratch,
			make([]uint32, index+1-len(rt.seenContactsScratch))...)
	}

	if rt.seenContactsScratch[index] == rt.gatherEpoch {
		return true
	}

	rt.seenContactsScratch[index] = rt.gatherEpoch

	return false
}

// collectBodyContacts normalizes and records one body's touching contact data into result.
func (rt *Runtime) collectBodyContacts(contacts []box2d.ContactData, result map[contactPairKey]contactPairInfo) {
	bw := rt.world

	for j := range contacts {
		cd := &contacts[j]
		if rt.markContactSeen(cd.ContactID) {
			continue
		}

		entityA, shapeIndexA := rt.shapeIdentity(cd.ShapeIDA)
		entityB, shapeIndexB := rt.shapeIdentity(cd.ShapeIDB)

		key := normalizeContactPairKey(entityA, shapeIndexA, entityB, shapeIndexB)
		// Guard against false negatives in the dense-index stamp; ContactID slot 0 being the
		// 1-based dense contact index is pinned by TestOracleContactID_CReference in pkg/box2d.
		if _, seen := result[key]; seen {
			continue
		}

		info := contactPairInfo{
			isSensor: bw.IsShapeSensor(cd.ShapeIDA) || bw.IsShapeSensor(cd.ShapeIDB),
		}

		fda := toFixtureFilterBits(bw.ShapeFilter(cd.ShapeIDA))
		fdb := toFixtureFilterBits(bw.ShapeFilter(cd.ShapeIDB))

		swapped := entityA != key.entityA || shapeIndexA != key.shapeIndexA
		if entityA == key.entityA && shapeIndexA == key.shapeIndexA {
			info.filterA = fda
			info.filterB = fdb
		} else {
			info.filterA = fdb
			info.filterB = fda
		}

		if cd.Manifold.PointCount > 0 {
			// The manifold normal points from Box2D shape A to shape B; flip it when normalization
			// swapped the endpoints. ClipPoint is in world space and needs no adjustment.
			normal := cd.Manifold.Normal
			if swapped {
				normal = box2d.Neg(normal)
			}

			info.normal = component.Vec2{X: normal.X, Y: normal.Y}
			info.normalValid = true
			info.point = component.Vec2{
				X: cd.Manifold.Points[0].ClipPoint.X,
				Y: cd.Manifold.Points[0].ClipPoint.Y,
			}
			info.pointValid = true
		}

		result[key] = info
	}
}

// refreshActiveContactsFromLive overwrites each activeContacts entry that still exists in live
// contacts with the latest filter/sensor snapshot. Reports whether persisted fields changed.
func (rt *Runtime) refreshActiveContactsFromLive() bool {
	if rt.world == nil || len(rt.activeContacts) == 0 {
		return false
	}

	live := rt.liveContacts()
	rt.gatherLiveContactsInto(live)

	dirty := false

	for k, prev := range rt.activeContacts {
		li, ok := live[k]
		if !ok {
			continue
		}

		rt.activeContacts[k] = li
		if prev.isSensor != li.isSensor || prev.filterA != li.filterA || prev.filterB != li.filterB {
			dirty = true
		}
	}

	return dirty
}

// makeShapeContactEvent fills entity/shape identity, sensor flag, and filter bits for a shape pair.
func (rt *Runtime) makeShapeContactEvent(
	kind contactLifecycleKind,
	sidA, sidB box2d.ShapeID,
) contactEvent {
	bw := rt.world
	entityA, shapeIndexA := rt.shapeIdentity(sidA)
	entityB, shapeIndexB := rt.shapeIdentity(sidB)

	return contactEvent{
		kind:        kind,
		filterA:     toFixtureFilterBits(bw.ShapeFilter(sidA)),
		filterB:     toFixtureFilterBits(bw.ShapeFilter(sidB)),
		entityA:     entityA,
		entityB:     entityB,
		shapeIndexA: shapeIndexA,
		shapeIndexB: shapeIndexB,
		isSensor:    bw.IsShapeSensor(sidA) || bw.IsShapeSensor(sidB),
	}
}

// applyManifold copies contact-begin manifold data into ev. ClipPoint is the manifold's
// world-space contact point; AnchorA/AnchorB are body-origin-relative.
func applyManifold(ev *contactEvent, m *box2d.Manifold) {
	if m.PointCount == 0 {
		return
	}

	ev.normal = component.Vec2{X: m.Normal.X, Y: m.Normal.Y}
	ev.normalValid = true
	ev.point = component.Vec2{X: m.Points[0].ClipPoint.X, Y: m.Points[0].ClipPoint.Y}
	ev.pointValid = true
}

// shapeIdentity resolves a Box2D shape ID to its (entity, collider shape index) pair via the
// body/shape user data written at creation time.
func (rt *Runtime) shapeIdentity(sid box2d.ShapeID) (cardinal.EntityID, int) {
	bw := rt.world
	bodyID := bw.ShapeBody(sid)
	entityID := cardinal.EntityID(bw.BodyUserData(bodyID))
	shapeIndex := int(uint32(bw.ShapeUserData(sid))) //nolint:gosec // packed from small shape index

	return entityID, shapeIndex
}

// toFixtureFilterBits converts a Box2D shape filter to the event filter bits type.
func toFixtureFilterBits(f box2d.Filter) event.FixtureFilterBits {
	return event.FixtureFilterBits{
		CategoryBits: f.CategoryBits,
		MaskBits:     f.MaskBits,
		GroupIndex:   int32(f.GroupIndex), //nolint:gosec // group indexes are small
	}
}

// normalizeContactPairKey returns a stable map key where the lexicographically smaller
// (entity, shapeIndex) pair is A.
func normalizeContactPairKey(
	entityA cardinal.EntityID, shapeIndexA int, entityB cardinal.EntityID, shapeIndexB int,
) contactPairKey {
	if entityA < entityB || (entityA == entityB && shapeIndexA <= shapeIndexB) {
		return contactPairKey{entityA: entityA, shapeIndexA: shapeIndexA, entityB: entityB, shapeIndexB: shapeIndexB}
	}

	return contactPairKey{entityA: entityB, shapeIndexA: shapeIndexB, entityB: entityA, shapeIndexB: shapeIndexA}
}

// contactInfoFromEvent maps event order into normalized contactPairKey order (filterA matches
// key.entityA's shape, and the normal points from key.entityA's shape to key.entityB's).
func contactInfoFromEvent(ev contactEvent, key contactPairKey) contactPairInfo {
	info := contactPairInfo{
		isSensor:    ev.isSensor,
		normal:      ev.normal,
		normalValid: ev.normalValid,
		point:       ev.point,
		pointValid:  ev.pointValid,
	}
	if ev.entityA == key.entityA && ev.shapeIndexA == key.shapeIndexA {
		info.filterA = ev.filterA
		info.filterB = ev.filterB
	} else {
		info.filterA = ev.filterB
		info.filterB = ev.filterA
		// Leave an invalid (zero) normal alone: negating it would cache -0 and make serialized
		// events differ from a restored world, which reloads +0.
		if ev.normalValid {
			info.normal = component.Vec2{X: -ev.normal.X, Y: -ev.normal.Y}
		}
	}

	return info
}

// makeContactEvent builds a contactEvent from a normalized key and contactPairInfo.
func makeContactEvent(kind contactLifecycleKind, key contactPairKey, info contactPairInfo) contactEvent {
	return contactEvent{
		kind:        kind,
		filterA:     info.filterA,
		filterB:     info.filterB,
		entityA:     key.entityA,
		entityB:     key.entityB,
		shapeIndexA: key.shapeIndexA,
		shapeIndexB: key.shapeIndexB,
		isSensor:    info.isSensor,
		normal:      info.normal,
		normalValid: info.normalValid,
		point:       info.point,
		pointValid:  info.pointValid,
	}
}

// compareContactEvent orders events deterministically: Begin before End, then lexicographically
// by normalized pair endpoints.
func compareContactEvent(a, b contactEvent) int {
	if c := cmp.Compare(a.kind, b.kind); c != 0 {
		return c
	}

	return compareContactPairEndpoints(
		a.entityA, a.shapeIndexA, a.entityB, a.shapeIndexB,
		b.entityA, b.shapeIndexA, b.entityB, b.shapeIndexB,
	)
}

func compareContactPairEndpoints(
	aEA cardinal.EntityID, aSA int, aEB cardinal.EntityID, aSB int,
	bEA cardinal.EntityID, bSA int, bEB cardinal.EntityID, bSB int,
) int {
	if c := cmp.Compare(aEA, bEA); c != 0 {
		return c
	}

	if c := cmp.Compare(aSA, bSA); c != 0 {
		return c
	}

	if c := cmp.Compare(aEB, bEB); c != 0 {
		return c
	}

	return cmp.Compare(aSB, bSB)
}

// emitContactEvent emits one contact or trigger system event directly on w.
func emitContactEvent(w *cardinal.World, ev contactEvent) {
	payload := event.ContactEventPayload{
		FilterA:     ev.filterA,
		FilterB:     ev.filterB,
		EntityA:     ev.entityA,
		EntityB:     ev.entityB,
		ShapeIndexA: ev.shapeIndexA,
		ShapeIndexB: ev.shapeIndexB,
		Normal:      ev.normal,
		NormalValid: ev.normalValid,
		Point:       ev.point,
		PointValid:  ev.pointValid,
	}
	if ev.isSensor {
		switch ev.kind {
		case contactLifecycleBegin:
			w.EmitSystemEvent(event.TriggerBeginEvent{ContactEventPayload: payload})
		case contactLifecycleEnd:
			w.EmitSystemEvent(event.TriggerEndEvent{ContactEventPayload: payload})
		}

		return
	}

	switch ev.kind {
	case contactLifecycleBegin:
		w.EmitSystemEvent(event.ContactBeginEvent{ContactEventPayload: payload})
	case contactLifecycleEnd:
		w.EmitSystemEvent(event.ContactEndEvent{ContactEventPayload: payload})
	}
}
