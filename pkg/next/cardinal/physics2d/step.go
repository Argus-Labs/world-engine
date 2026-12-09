package physics2d

import (
	"log/slog"
	"time"

	"github.com/argus-labs/world-engine/pkg/box2d"
	"github.com/argus-labs/world-engine/pkg/next/cardinal"
)

// step is the system that advances the simulation by one tick. In order: it rebuilds the Box2D
// world if the shard dropped it, or else applies what the game wrote to the tables since the last
// step; it steps Box2D; it sends the contact signals; and it writes the new poses, velocities and
// sleep states back to the tables.
type step struct {
	Engine     cardinal.Res[*engine]
	Transforms cardinal.Write[Transform2D]
	Velocities cardinal.Write[Velocity2D]
	Bodies     cardinal.Write[PhysicsBody2D]
	Contacts   cardinal.WriteSingleton[ActiveContacts]

	ContactBegin cardinal.Send[ContactBegin]
	ContactEnd   cardinal.Send[ContactEnd]
	TriggerBegin cardinal.Send[TriggerBegin]
	TriggerEnd   cardinal.Send[TriggerEnd]

	Log cardinal.Log
}

// Run implements the system.
func (s step) Run(tick cardinal.Tick) {
	e := s.Engine.Get()
	t := tables{
		transforms: s.Transforms.Read,
		velocities: s.Velocities.Read,
		bodies:     s.Bodies.Read,
		log:        s.Log,
	}

	if !e.ensure(t) {
		e.sync(t)
	}

	e.settle(s.Contacts.Get().Pairs)
	e.world.Step(stepLength(tick), e.subSteps)

	s.flushContacts(e)
	s.writeBack(e)
}

// stepLength is the simulated time of one tick in seconds. A shard's tick is a whole number of
// nanoseconds, the second divided by its tick rate and rounded down; the step is one over that
// rate, so a 60 Hz shard steps by exactly 1/60 s.
func stepLength(tick cardinal.Tick) float64 {
	d := tick.Duration()

	rate := (time.Second + d/2) / d
	if rate < 1 {
		return float64(d) / float64(time.Second)
	}

	return 1 / float64(rate)
}

// flushContacts sends the contact signals of the step that just ran and stores the new list of
// touching pairs, if it changed.
func (s step) flushContacts(e *engine) {
	// Listing every touching pair costs a walk over every body, and most ticks of a scene at rest
	// change none of them. The pairs can only have changed if Box2D saw a touch begin or end in
	// this step, or the sync did something that makes and breaks contacts behind its back.
	if !e.contactsDirty && e.quietStep() {
		return
	}

	e.contactsDirty = false

	live := e.gatherLive()
	prev := s.Contacts.Get().Pairs

	if len(e.carried) == 0 && samePairs(prev, live) {
		return
	}

	next, changed := e.diffContacts(prev, live, contactSink{
		contactBegin: s.ContactBegin,
		contactEnd:   s.ContactEnd,
		triggerBegin: s.TriggerBegin,
		triggerEnd:   s.TriggerEnd,
	})

	if changed {
		s.Contacts.Set(ActiveContacts{Pairs: cardinal.ListOf(next...)})
	}
}

// quietStep reports whether Box2D saw no contact and no sensor overlap begin or end in the step
// that just ran. Every shape the module builds has sensor events on, chains included, and every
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

func samePairs(prev cardinal.List[ContactPair], live []liveContact) bool {
	if prev.Len() != len(live) {
		return false
	}

	for i, p := range prev.All() {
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
func (s step) writeBack(e *engine) {
	for i := range e.world.BodyEvents().MoveEvents {
		ev := &e.world.BodyEvents().MoveEvents[i]

		b := e.bodies[cardinal.Entity(ev.UserData)]
		if b == nil || !b.live {
			continue
		}

		// A body of a carried pair that the step woke: what it carries has to wake before the next.
		e.touched = e.touched || b.carried

		if b.def.BodyType != BodyTypeManual && !s.writeMotion(e, b, ev.Transform) {
			continue
		}

		s.setAwake(b, !ev.FellAsleep)
	}

	if !e.sleepRequested {
		return
	}

	// The sync put a body to sleep, and its island with it. Box2D lists none of them as moved, so
	// find them. A sleeping body has no velocity: the table says so too, or a rebuild would set
	// the body moving again.
	e.sleepRequested = false

	for _, b := range e.order {
		if !b.live || !b.def.Active {
			continue
		}

		if b.def.BodyType == BodyTypeStatic {
			// A sleeper that was made static keeps no stamp: it is no longer asleep, it is static.
			s.setStamp(b, b.def.Awake, 0)
			continue
		}

		awake := e.world.IsBodyAwake(b.id)
		s.setAwake(b, awake)

		if !awake && b.def.BodyType != BodyTypeManual && b.velocity != (Velocity2D{}) {
			b.velocity = Velocity2D{}
			s.Velocities.Set(b.entity, b.velocity)
		}
	}
}

// writeMotion writes the pose and velocity Box2D holds for a body to the tables, and reports
// whether the body is still simulated.
//
// What it writes is checked as a rebuild would check it. A pose or velocity outside the limits of
// Validate is written as it is, and the body is taken out of Box2D: the entity's components are
// no longer valid, so a rebuild would leave it out too. This is what happens to a body that falls
// out of the world. Numbers that are not finite are never written: the body is made inactive
// where it last validly was. Validate's limits exist so that this cannot happen, and it is here
// in case it does: a number that is not finite has no one bit pattern, so one in a table could
// split the digests of two machines.
func (s step) writeMotion(e *engine, b *body, transform box2d.Transform) bool {
	linear := e.world.BodyLinearVelocity(b.id)
	tr := Transform2D{Position: Vec2{X: transform.P.X, Y: transform.P.Y}, Rotation: angleOf(transform.Q)}
	vel := Velocity2D{Linear: Vec2{X: linear.X, Y: linear.Y}, Angular: e.world.BodyAngularVelocity(b.id)}

	if !finiteMotion(tr, vel) {
		s.deactivate(e, b)
		return false
	}

	b.transform, b.velocity = tr, vel
	s.Transforms.Set(b.entity, tr)
	s.Velocities.Set(b.entity, vel)

	if err := validateMotion(tr, vel); err != nil {
		e.destroyBody(b)
		e.reject(b, err, s.Log)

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
func (s step) deactivate(e *engine, b *body) {
	b.def.Active = false
	if row := s.Bodies.Mut(b.entity); row != nil {
		row.Active = false
	}

	// A new body, as a rebuild would make it: the old one holds the numbers that are not finite.
	e.destroyBody(b)
	e.createBody(b, &entry{entity: b.entity, transform: b.transform, velocity: b.velocity, def: b.def})

	s.Log.Error("physics2d: body made inactive: the simulation gave it a pose that is not finite",
		slog.Uint64("entity", uint64(b.entity)))
}

// setAwake records a body's sleep state in its row: the flag, and the stamp of what fell asleep
// if it is asleep.
func (s step) setAwake(b *body, awake bool) {
	if awake {
		s.setStamp(b, true, 0)
		return
	}

	s.setStamp(b, false, sleepStamp(b.transform, &b.def))
}

func (s step) setStamp(b *body, awake bool, stamp uint64) {
	if b.def.Awake == awake && b.def.SleepStamp == stamp {
		return
	}

	b.def.Awake, b.def.SleepStamp = awake, stamp
	if row := s.Bodies.Mut(b.entity); row != nil {
		row.Awake, row.SleepStamp = awake, stamp
	}
}

// drain is the last system of the module. It receives the four contact signals and does nothing
// with them: a shard refuses to start if a signal is sent and no later system receives it, and a
// game that reads only some of the four would otherwise have to declare receivers for the rest.
type drain struct {
	ContactBegin cardinal.Recv[ContactBegin]
	ContactEnd   cardinal.Recv[ContactEnd]
	TriggerBegin cardinal.Recv[TriggerBegin]
	TriggerEnd   cardinal.Recv[TriggerEnd]
}

// Run implements the system.
func (drain) Run(cardinal.Tick) {}
