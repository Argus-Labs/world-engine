package physics

import (
	"log/slog"
	"time"

	"github.com/argus-labs/world-engine/pkg/box2d"
	"github.com/argus-labs/world-engine/world"
)

// Step advances the simulation by one tick and reports the contacts that began and ended in it.
// In order: it applies what was written to the three tables since the last step, steps Box2D by
// ctx.Interval(), diffs the touching pairs against ActiveContacts, and writes the new poses,
// velocities and sleep states back to the tables.
//
// Call it once a tick from Update (or from a World.Do in a test). The result is valid until the
// next Step.
func (s *Space) Step(ctx *world.Context) Contacts {
	s.out.clear()
	s.moved = s.moved[:0]
	s.movedSorted = false
	s.ensureWorld()

	e := &s.eng
	s.sync(ctx.Log)
	e.world.Step(stepLength(ctx.Interval()), e.subSteps)

	s.flushContacts()
	s.writeBack(ctx.Log)

	return s.out
}

// stepLength is the simulated time of one tick in seconds. A world's tick is a whole number of
// nanoseconds, the second divided by its tick rate and rounded down; the step is one over that
// rate, so a 60 Hz world steps by exactly 1/60 s.
func stepLength(d time.Duration) float64 {
	rate := (time.Second + d/2) / d
	if rate < 1 {
		return float64(d) / float64(time.Second)
	}

	return 1 / float64(rate)
}

// flushContacts reports the contacts of the step that just ran and stores the new list of
// touching pairs, if it changed.
func (s *Space) flushContacts() {
	e := &s.eng

	// Listing every touching pair costs a walk over every body, and most ticks of a scene at rest
	// change none of them. The pairs can only have changed if Box2D saw a touch begin or end in
	// this step, or the sync did something that makes and breaks contacts behind its back.
	if !e.contactsDirty && e.quietStep() {
		return
	}

	e.contactsDirty = false

	live := e.gatherLive()
	prev := s.contacts

	if samePairs(prev, live) {
		return
	}

	next, changed := diffContacts(prev, live, &s.out)
	if changed {
		s.contacts = next
	}
}

// quietStep reports whether Box2D saw no contact and no sensor overlap begin or end in the step
// that just ran. Every shape the space builds has sensor events on, chains included, and every
// one but a chain's segments has contact events on. A contact needs them on one of its two shapes,
// and Box2D makes no contact between two segments, chained or not: the other shape of a chain
// segment's contact is a circle, a capsule or a polygon, which has them on, whatever body either
// belongs to. So a touch that begins or ends in a step is always in these lists.
func (e *engine) quietStep() bool {
	contacts := e.world.ContactEvents()
	sensors := e.world.SensorEvents()

	return len(contacts.BeginEvents) == 0 && len(contacts.EndEvents) == 0 &&
		len(sensors.BeginEvents) == 0 && len(sensors.EndEvents) == 0
}

func samePairs(prev []ContactPair, live []liveContact) bool {
	if len(prev) != len(live) {
		return false
	}

	for i, p := range prev {
		if live[i].pair != p {
			return false
		}
	}

	return true
}

// writeBack copies what the step changed in Box2D to the tables: the pose, velocity and sleep
// state of every dynamic and kinematic body that was awake during it, and the sleep state of
// every manual body that was. Box2D lists exactly those bodies as moved. A static body does not
// move, and a manual body is placed by the game.
func (s *Space) writeBack(log *slog.Logger) {
	e := &s.eng

	moveEvents := e.world.BodyEvents().MoveEvents
	for i := range moveEvents {
		ev := &moveEvents[i]

		b := e.bodies[world.ID(ev.UserData)]
		if b == nil || !b.live {
			continue
		}

		if b.def.BodyType != BodyTypeManual && !s.writeMotion(b, ev.Transform, log) {
			continue
		}

		s.setAwake(b, !ev.FellAsleep)
	}

	if !e.sleepRequested {
		return
	}

	// The sync put a body to sleep, and its island with it. Box2D lists none of them as moved, so
	// find them. A sleeping body has no velocity: the table says so too.
	e.sleepRequested = false

	for _, b := range e.order {
		if !b.live || !b.def.Active || b.def.BodyType == BodyTypeStatic {
			continue
		}

		awake := e.world.IsBodyAwake(b.id)
		s.setAwake(b, awake)

		if !awake && b.def.BodyType != BodyTypeManual && b.velocity != (Velocity2D{}) {
			b.velocity = Velocity2D{}
			s.Velocities.Set(b.entity, b.velocity)
			s.moved = append(s.moved, movedBody{
				id:  b.entity,
				pos: b.transform.Position,
				vel: Vec2{},
			})
		}
	}
}

// writeMotion writes the pose and velocity Box2D holds for a body to the tables, and reports
// whether the body is still simulated.
//
// What it writes is checked as the sync would check it. A pose or velocity outside the limits of
// Validate is written as it is, and the body is taken out of Box2D: the entity's components are
// no longer valid. This is what happens to a body that falls out of the world. Numbers that are
// not finite are never written: the body is made inactive where it last validly was.
func (s *Space) writeMotion(b *body, transform box2d.Transform, log *slog.Logger) bool {
	e := &s.eng
	linear := e.world.BodyLinearVelocity(b.id)
	tr := Transform2D{Position: Vec2{X: transform.P.X, Y: transform.P.Y}, Rotation: box2d.RotGetAngle(transform.Q)}
	vel := Velocity2D{Linear: Vec2{X: linear.X, Y: linear.Y}, Angular: e.world.BodyAngularVelocity(b.id)}

	if !finiteMotion(tr, vel) {
		s.deactivate(b, log)
		return false
	}

	prevTr := b.transform
	prevVel := b.velocity
	b.transform, b.velocity = tr, vel
	s.Transforms.Set(b.entity, tr)
	s.Velocities.Set(b.entity, vel)

	if s.hasPublicTransforms && !sameTransform(prevTr, tr) {
		s.publicTransforms.Set(b.entity, tr)
	}

	if !sameTransform(prevTr, tr) || !sameVelocity(prevVel, vel) {
		s.moved = append(s.moved, movedBody{
			id:  b.entity,
			pos: tr.Position,
			vel: vel.Linear,
		})
	}

	if err := validateMotion(tr, vel); err != nil {
		e.destroyBody(b)
		e.reject(b, err, log)

		return false
	}

	return true
}

func finiteMotion(tr Transform2D, vel Velocity2D) bool {
	return isFinite(tr.Position.X) && isFinite(tr.Position.Y) && isFinite(tr.Rotation) &&
		isFinite(vel.Linear.X) && isFinite(vel.Linear.Y) && isFinite(vel.Angular)
}

// deactivate makes a body inactive, in the table and in Box2D, with the pose and velocity the
// table still holds for it.
func (s *Space) deactivate(b *body, log *slog.Logger) {
	b.def.Active = false
	if row, ok := s.Bodies.Mut(b.entity); ok {
		row.Active = false
	}

	// A new body: the old one holds the numbers that are not finite.
	s.eng.destroyBody(b)
	s.eng.createBody(b, &b.def)

	log.Error("physics: body made inactive: the simulation gave it a pose that is not finite",
		slog.Uint64("entity", uint64(b.entity)))
}

// setAwake records a body's sleep state in its row.
func (s *Space) setAwake(b *body, awake bool) {
	if b.def.Awake == awake {
		return
	}

	b.def.Awake = awake
	if row, ok := s.Bodies.Mut(b.entity); ok {
		row.Awake = awake
	}
}
