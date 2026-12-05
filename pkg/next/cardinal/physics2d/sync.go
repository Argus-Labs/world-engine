package physics2d

import (
	"github.com/argus-labs/world-engine/pkg/box2d"
	"github.com/argus-labs/world-engine/pkg/next/cardinal"
)

// sync brings an existing world up to date with the tables: it gives a body to every entity that
// gained the three components, applies every component value that differs from what Box2D was
// last given, and removes the body of every entity that lost a component or was destroyed.
//
// It walks the body table in row order, which is state, and then its own records in their order,
// so the order of what it asks of Box2D is the same in every run.
func (e *engine) sync(t tables) {
	e.epoch++

	for entity, pb := range t.bodies.All() {
		en, ok := readEntry(t, entity, pb)
		if !ok {
			continue
		}

		b := e.bodies[entity]
		if b == nil {
			e.admit(e.track(entity), &en, t.log)
			continue
		}

		b.seen = e.epoch

		if sameTransform(b.transform, en.transform) && sameVelocity(b.velocity, en.velocity) &&
			sameBody(&b.def, &en.def) {
			continue
		}

		e.update(b, &en, t.log)
	}

	// A record the walk did not stamp is an entity that no longer has all three components.
	for i := 0; i < len(e.order); {
		b := e.order[i]
		if b.seen == e.epoch {
			i++
			continue
		}

		e.destroyBody(b)
		e.untrack(b)
	}
}

// validateChanged is validateEntry for a record that is live. Its components were valid when the
// sync last looked, so only the ones that changed are checked: a game that steers two hundred
// bodies a tick does not pay to have their shapes validated two hundred times.
func validateChanged(b *body, en *entry) error {
	if !sameTransform(b.transform, en.transform) {
		if err := en.transform.Validate(); err != nil {
			return err
		}
	}

	if !sameVelocity(b.velocity, en.velocity) {
		if err := en.velocity.Validate(); err != nil {
			return err
		}
	}

	if !sameParams(&b.def, &en.def) || !b.def.Shapes.EqualFunc(en.def.Shapes, sameShape) {
		return en.def.Validate()
	}

	return nil
}

// update applies an entity's edited components to its record.
func (e *engine) update(b *body, en *entry, log cardinal.Log) {
	if !b.live {
		e.admit(b, en, log)
		return
	}

	if err := validateChanged(b, en); err != nil {
		// What cannot be simulated is taken out of the simulation, as a rebuild would leave it out.
		e.destroyBody(b)
		e.admit(b, en, log)

		return
	}

	prev := entry{transform: b.transform, velocity: b.velocity, def: b.def}
	b.transform, b.velocity, b.def = en.transform, en.velocity, en.def
	e.touched = e.touched || b.carried

	pb := &en.def
	if prev.def.BodyType != pb.BodyType {
		e.disturb(b)
	}

	// A change to the body's parameters or its mass can change the velocity Box2D holds without
	// being asked: a body that is enabled or stops being static starts from rest, and a centre of
	// mass that moves takes the velocity of the point it moves to. The table is the truth, so the
	// velocity is set again after either.
	restate := !sameParams(&prev.def, pb)
	if restate {
		e.applyParams(b, pb)
	}

	if !sameTransform(prev.transform, en.transform) {
		e.world.SetBodyTransform(b.id,
			box2d.Vec2{X: en.transform.Position.X, Y: en.transform.Position.Y}, makeRot(en.transform.Rotation))
	}

	if e.applyShapes(b, prev.def.Shapes, pb.Shapes) {
		restate = true
	}

	prevLinear, prevAngular := effectiveVelocity(&prev.def, prev.velocity)
	linear, angular := effectiveVelocity(pb, en.velocity)

	if restate || angular != prevAngular {
		e.world.SetBodyAngularVelocity(b.id, angular)
	}

	if restate || linear != prevLinear {
		e.world.SetBodyLinearVelocity(b.id, linear)
	}

	// An edit that sets Awake is a request to wake or to sleep, and so is a body written asleep
	// with no stamp: a sleeping body replaced by a new one that is asleep too. Any other edit is
	// a disturbance, and wakes the body. A rebuild reads the same from the tables: see builtAsleep.
	awake := true

	switch {
	case pb.Awake != prev.def.Awake:
		awake = pb.Awake
	case !pb.Awake && pb.SleepStamp == 0:
		awake = false
	}

	if pb.Active {
		e.world.SetBodyAwake(b.id, awake)
		// Putting one body to sleep puts its whole island to sleep, and Box2D reports none of them.
		e.sleepRequested = e.sleepRequested || !awake
	}

	// A static body does not wake to have an old stamp cleared.
	if pb.BodyType == BodyTypeStatic && pb.SleepStamp != 0 {
		e.sleepRequested = true
	}
}

// applyParams sets everything about a body that is neither its pose, its velocity nor its shapes.
func (e *engine) applyParams(b *body, pb *PhysicsBody2D) {
	e.contactsDirty = true

	w := e.world
	w.SetBodyType(b.id, boxBodyType(pb.BodyType))
	w.SetBodyLinearDamping(b.id, pb.LinearDamping)
	w.SetBodyAngularDamping(b.id, pb.AngularDamping)
	w.SetBodyGravityScale(b.id, pb.GravityScale)

	switch enabled := w.IsBodyEnabled(b.id); {
	case pb.Active && !enabled:
		w.EnableBody(b.id)
	case !pb.Active && enabled:
		w.DisableBody(b.id)
	}

	w.SetBodyBullet(b.id, pb.Bullet)

	locks := w.BodyMotionLocks(b.id)
	locks.AngularZ = pb.FixedRotation
	w.SetBodyMotionLocks(b.id, locks)

	w.EnableBodySleep(b.id, pb.SleepingAllowed)
}

// applyShapes brings a body's shapes up to date, and reports whether that changed the body's
// mass. Friction, restitution, density and the filter are set on the existing shape. Any other
// difference, a different number of shapes, or any difference in a chain, replaces every shape of
// the body.
func (e *engine) applyShapes(b *body, prev, next cardinal.List[ColliderShape]) bool {
	if prev.EqualFunc(next, sameShape) {
		return false
	}

	e.contactsDirty = true

	if prev.Len() != next.Len() || !prev.EqualFunc(next, sameStructure) {
		e.replaceShapes(b, next)
		return true
	}

	densityChanged := false

	for i, sh := range next.All() {
		old := prev.At(i)
		if sameMaterial(&old, &sh) {
			continue
		}

		// A chain's material is part of its structure, so a slot that gets here has a shape.
		id := b.shapes[i]
		if id.IsNull() {
			continue
		}

		e.world.SetShapeFriction(id, sh.Friction)
		e.world.SetShapeRestitution(id, sh.Restitution)

		if old.Filter() != sh.Filter() {
			e.world.SetShapeFilter(id, boxFilter(&sh))
			e.disturb(b)
		}

		if !sameFloat(old.Density, sh.Density) {
			e.world.SetShapeDensity(id, sh.Density, false)

			densityChanged = true
		}
	}

	if densityChanged {
		e.world.ApplyBodyMassFromShapes(b.id)
	}

	return densityChanged
}

func (e *engine) replaceShapes(b *body, shapes cardinal.List[ColliderShape]) {
	// Chains first: destroying a chain destroys its segments, which are shapes of the body too.
	for _, chain := range b.chains {
		e.world.DestroyChain(chain)
	}

	for _, id := range b.shapes {
		if !id.IsNull() {
			e.world.DestroyShape(id, false)
		}
	}

	e.attachShapes(b, shapes)
	e.world.ApplyBodyMassFromShapes(b.id)
	e.disturb(b)
}

// sameParams compares what applyParams sets.
func sameParams(a, b *PhysicsBody2D) bool {
	return a.BodyType == b.BodyType &&
		sameFloat(a.LinearDamping, b.LinearDamping) &&
		sameFloat(a.AngularDamping, b.AngularDamping) &&
		sameFloat(a.GravityScale, b.GravityScale) &&
		a.Active == b.Active &&
		a.SleepingAllowed == b.SleepingAllowed &&
		a.Bullet == b.Bullet &&
		a.FixedRotation == b.FixedRotation
}

func sameBody(a, b *PhysicsBody2D) bool {
	return sameParams(a, b) && a.Awake == b.Awake && a.SleepStamp == b.SleepStamp &&
		a.Shapes.EqualFunc(b.Shapes, sameShape)
}

func sameShape(a, b ColliderShape) bool {
	return sameStructure(a, b) && sameMaterial(&a, &b)
}

// sameMaterial compares the fields of a shape Box2D can change in place.
func sameMaterial(a, b *ColliderShape) bool {
	return sameFloat(a.Friction, b.Friction) &&
		sameFloat(a.Restitution, b.Restitution) &&
		sameFloat(a.Density, b.Density) &&
		a.CategoryBits == b.CategoryBits &&
		a.MaskBits == b.MaskBits &&
		a.GroupIndex == b.GroupIndex
}

// sameStructure compares the fields of a shape that Box2D can only change by building a new one:
// its type, whether it is a sensor, where it sits on the body and its geometry. A chain is all
// structure: its material is given per segment when it is built.
func sameStructure(a, b ColliderShape) bool {
	if a.ShapeType != b.ShapeType || a.IsSensor != b.IsSensor ||
		!sameVec(a.LocalOffset, b.LocalOffset) || !sameFloat(a.LocalRotation, b.LocalRotation) {
		return false
	}

	if isChain(a.ShapeType) && !sameMaterial(&a, &b) {
		return false
	}

	return sameFloat(a.Radius, b.Radius) &&
		sameVec(a.HalfExtents, b.HalfExtents) &&
		sameVec(a.CapsuleCenter1, b.CapsuleCenter1) &&
		sameVec(a.CapsuleCenter2, b.CapsuleCenter2) &&
		sameVec(a.EdgeVertices[0], b.EdgeVertices[0]) &&
		sameVec(a.EdgeVertices[1], b.EdgeVertices[1]) &&
		a.VertexCount == b.VertexCount &&
		// Every slot, used or not: Validate reads them all, so a change to any of them can change
		// whether the body is simulated.
		samePoints(&a.Vertices, &b.Vertices) &&
		a.ChainPoints.EqualFunc(b.ChainPoints, sameVec)
}

func samePoints(a, b *[MaxPolygonVertices]Vec2) bool {
	for i := range a {
		if !sameVec(a[i], b[i]) {
			return false
		}
	}

	return true
}
