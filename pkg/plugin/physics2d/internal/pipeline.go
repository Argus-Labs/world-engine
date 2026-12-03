package internal

import (
	"errors"

	"github.com/argus-labs/world-engine/pkg/cardinal"
	"github.com/argus-labs/world-engine/pkg/plugin/physics2d/component"
	"github.com/argus-labs/world-engine/pkg/plugin/physics2d/event"
	"github.com/rotisserie/eris"
)

// Handles carries the registered Cardinal component and system-event handles the physics systems
// use. Plugin.Register builds it once, so the systems never look a type up by name per tick.
type Handles struct {
	Transform      cardinal.Component[component.Transform2D]
	Velocity       cardinal.Component[component.Velocity2D]
	Body           cardinal.Component[component.PhysicsBody2D]
	SingletonTag   cardinal.Component[component.PhysicsSingletonTag]
	ActiveContacts cardinal.Component[component.ActiveContacts]

	ContactBegin cardinal.SystemEvent[event.ContactBeginEvent]
	ContactEnd   cardinal.SystemEvent[event.ContactEndEvent]
	TriggerBegin cardinal.SystemEvent[event.TriggerBeginEvent]
	TriggerEnd   cardinal.SystemEvent[event.TriggerEndEvent]
}

// bodyQuery matches entities that participate in 2D physics (ECS authoritative).
type bodyQuery = cardinal.TripleQuery[component.Transform2D, component.Velocity2D, component.PhysicsBody2D]

// singletonQuery matches the plugin singleton (ActiveContacts) exactly.
type singletonQuery = cardinal.PairQuery[component.PhysicsSingletonTag, component.ActiveContacts]

// systemQueries holds the queries both physics systems build once from Handles.
type systemQueries struct {
	handles   Handles
	bodies    bodyQuery
	singleton singletonQuery
}

func newSystemQueries(h Handles) systemQueries {
	return systemQueries{
		handles:   h,
		bodies:    cardinal.Query3(h.Transform, h.Velocity, h.Body),
		singleton: cardinal.Query2(h.SingletonTag, h.ActiveContacts).Exact(),
	}
}

// InitSystem runs once at world init: ensures the plugin singleton exists and builds the Box2D
// world from current ECS entities.
type InitSystem struct {
	rt *Runtime
	q  systemQueries
}

// NewInitSystem returns the Init-phase system bound to rt and h.
func NewInitSystem(rt *Runtime, h Handles) *InitSystem {
	return &InitSystem{rt: rt, q: newSystemQueries(h)}
}

// Run creates the singleton entity (if absent) and rebuilds the Box2D world from ECS.
func (s *InitSystem) Run(w *cardinal.World) {
	rt := s.rt

	s.q.ensurePhysicsSingleton(w)

	entries := rt.gatherEntries(s.q.bodies)
	if err := rt.fullRebuildFromECS(entries); err != nil {
		panic(eris.Wrap(err, "physics2d: fullRebuildFromECS failed"))
	}
}

// PipelineSystem runs the full physics pipeline atomically on PreUpdate:
// reconcile -> step + flush contacts -> writeback.
// Combining all three phases into one system guarantees the scheduler cannot interleave game
// logic between them, while contact/trigger system events stay visible for the rest of the tick.
type PipelineSystem struct {
	rt      *Runtime
	q       systemQueries
	emitter contactEmitter
}

// NewPipelineSystem returns the atomic PreUpdate physics pipeline bound to rt and h.
func NewPipelineSystem(rt *Runtime, h Handles) *PipelineSystem {
	return &PipelineSystem{
		rt: rt,
		q:  newSystemQueries(h),
		emitter: contactEmitter{
			contactBegin: h.ContactBegin,
			contactEnd:   h.ContactEnd,
			triggerBegin: h.TriggerBegin,
			triggerEnd:   h.TriggerEnd,
		},
	}
}

// Run reconciles ECS into Box2D (or rebuilds after Reset), steps the simulation, flushes contact
// and trigger system events, persists ActiveContacts if dirty, and writes poses/velocities back.
func (s *PipelineSystem) Run(w *cardinal.World) {
	rt := s.rt

	activeContacts := s.q.ensurePhysicsSingleton(w)
	entries := rt.gatherEntries(s.q.bodies)

	if rt.world == nil {
		if err := rt.fullRebuildFromECS(entries); err != nil {
			w.Logger().Error().Err(err).Msg("physics2d: fullRebuildFromECS failed (nil world recovery)")
		}

		return
	}

	if err := rt.reconcileFromECS(entries); err != nil {
		w.Logger().Error().Err(err).Msg("physics2d: reconcileFromECS failed")
	}

	rt.stepAndFlush(&s.emitter, activeContacts)
	rt.writeback(s.q.bodies)
}

// ensurePhysicsSingleton returns the plugin singleton's ActiveContacts, creating the entity if
// absent. Called from both Init and PreUpdate so snapshot restore (which may overwrite ECS after
// Init) still has persisted ActiveContacts storage before the first physics step. The pointer is
// valid only until the next structural ECS change, so callers fetch it fresh each Run.
func (q systemQueries) ensurePhysicsSingleton(w *cardinal.World) *component.ActiveContacts {
	_, _, ac, err := q.singleton.Single()
	if err == nil {
		return ac
	}

	if errors.Is(err, cardinal.ErrSingleMultipleResult) {
		panic(eris.New("physics2d: more than one physics singleton entity (PhysicsSingletonTag)"))
	}

	if !errors.Is(err, cardinal.ErrSingleNoResult) {
		panic(eris.Wrap(err, "physics2d: singleton.Single()"))
	}

	eid := w.Create()
	q.handles.SingletonTag.Set(eid, component.PhysicsSingletonTag{})

	return q.handles.ActiveContacts.Set(eid, component.ActiveContacts{})
}

// gatherEntries collects physics entities into rt.entriesScratch so rebuild and reconcile reuse one
// buffer without reallocating each tick, clearing the unused tail so destroyed entities' component
// memory is not pinned past this tick.
//
// Each entry is a value copy of the components, but PhysicsBody2D.Shapes still shares its backing
// array with ECS storage. Entries are read-only and live for this tick only; the shadow takes its
// own deep copy (newShadowState).
func (rt *Runtime) gatherEntries(bodies bodyQuery) []physicsEntry {
	entries := rt.entriesScratch[:0]

	for eid, row := range bodies.All() {
		entries = append(entries, physicsEntry{
			entityID:    eid,
			transform:   *row.A,
			velocity:    *row.B,
			physicsBody: *row.C,
		})
	}

	rt.entriesScratch = clearScratchTail(entries)

	return entries
}
