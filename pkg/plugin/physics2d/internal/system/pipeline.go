package system

import (
	"github.com/argus-labs/world-engine/pkg/cardinal"
	physicscomp "github.com/argus-labs/world-engine/pkg/plugin/physics2d/component"
	physicevent "github.com/argus-labs/world-engine/pkg/plugin/physics2d/event"
	"github.com/argus-labs/world-engine/pkg/plugin/physics2d/internal"
)

// PhysicsPipelineSystem runs the full physics pipeline atomically: reconcile -> step -> writeback.
// Combining all three phases into a single system guarantees the scheduler cannot interleave game
// code between them.
type PhysicsPipelineSystem struct {
	rt        *internal.Runtime
	handles   Handles
	bodies    cardinal.TripleQuery[physicscomp.Transform2D, physicscomp.Velocity2D, physicscomp.PhysicsBody2D]
	singleton cardinal.PairQuery[physicscomp.PhysicsSingletonTag, physicscomp.ActiveContacts]
	emitter   contactEmitterBridge
}

// contactEmitterBridge forwards flushed contact/trigger events to the typed system event handles.
type contactEmitterBridge struct {
	contactBegin cardinal.SystemEvent[physicevent.ContactBeginEvent]
	contactEnd   cardinal.SystemEvent[physicevent.ContactEndEvent]
	triggerBegin cardinal.SystemEvent[physicevent.TriggerBeginEvent]
	triggerEnd   cardinal.SystemEvent[physicevent.TriggerEndEvent]
}

func (b contactEmitterBridge) EmitContactBegin(e physicevent.ContactBeginEvent) {
	b.contactBegin.Emit(e)
}

func (b contactEmitterBridge) EmitContactEnd(e physicevent.ContactEndEvent) {
	b.contactEnd.Emit(e)
}

func (b contactEmitterBridge) EmitTriggerBegin(e physicevent.TriggerBeginEvent) {
	b.triggerBegin.Emit(e)
}

func (b contactEmitterBridge) EmitTriggerEnd(e physicevent.TriggerEndEvent) {
	b.triggerEnd.Emit(e)
}

// loadContactBaseline locates the physics singleton entity and seeds the runtime's contact-dedupe
// baseline from it when the runtime has none (e.g. right after a snapshot restore or Reset).
func loadContactBaseline(
	rt *internal.Runtime,
	w *cardinal.World,
	singleton cardinal.PairQuery[physicscomp.PhysicsSingletonTag, physicscomp.ActiveContacts],
) (*physicscomp.ActiveContacts, bool) {
	var acPtr *physicscomp.ActiveContacts

	for _, pair := range singleton.All() {
		acPtr = pair.B
		break
	}

	if acPtr == nil {
		w.Logger().Error().
			Msg("physics2d: physics singleton entity missing; contact dedupe has no persisted baseline")

		if rt.SuppressContactsStep {
			rt.NoPersistedActiveContactsBaseline = true
		}

		return nil, false
	}

	if rt.ActiveContacts == nil {
		rt.LoadActiveContactsFromComponent(*acPtr)
	}

	return acPtr, true
}

// NewPhysicsPipelineSystem returns the full physics pipeline as one atomic unit, bound to rt and
// handles. The plugin registers it on cardinal.PreUpdate so simulation and writeback finish before
// cardinal.Update game logic in the same tick, while contact/trigger system events remain visible
// until the tick ends.
//
// Phases:
//  1. Reconcile: sync ECS -> Box2D (create/update/destroy bodies from component changes)
//  2. Step: advance physics simulation, buffer contact/trigger events
//  3. Writeback: sync Box2D -> ECS (write post-step positions/velocities directly into ECS storage)
func NewPhysicsPipelineSystem(rt *internal.Runtime, handles Handles) *PhysicsPipelineSystem {
	return &PhysicsPipelineSystem{
		rt:        rt,
		handles:   handles,
		bodies:    cardinal.Query3(handles.Transform, handles.Velocity, handles.Body),
		singleton: cardinal.Query2(handles.SingletonTag, handles.ActiveContacts).Exact(),
		emitter: contactEmitterBridge{
			contactBegin: handles.ContactBegin,
			contactEnd:   handles.ContactEnd,
			triggerBegin: handles.TriggerBegin,
			triggerEnd:   handles.TriggerEnd,
		},
	}
}

func (s *PhysicsPipelineSystem) Run(w *cardinal.World) {
	rt := s.rt
	// Gather buffers stay on Runtime so Reset can drop their component values and pointers.
	// Keep* clears the unused tail. Systems in one world use this scratch sequentially.
	// --- 1. Reconcile (ECS -> Box2D) ---
	ensurePhysicsSingleton(w, s.singleton, s.handles.SingletonTag, s.handles.ActiveContacts)

	entries := rt.KeepRebuildEntriesScratch(
		gatherRebuildEntries(rt.RebuildEntriesScratch(), s.bodies))

	if !rt.WorldExists() {
		if err := rt.FullRebuildFromECS(rt.Gravity, entries); err != nil {
			w.Logger().Error().Err(err).Msg("physics2d: FullRebuildFromECS failed (nil world recovery)")
		}

		return
	}

	if err := rt.ReconcileFromECS(entries); err != nil {
		w.Logger().Error().Err(err).Msg("physics2d: ReconcileFromECS failed")
	}

	// --- 2. Step + flush contacts ---
	acPtr, singletonFound := loadContactBaseline(rt, w, s.singleton)

	rt.SetStepEmitter(s.emitter)
	rt.Step()
	rt.FlushBufferedContacts()

	if singletonFound && rt.ActiveContactsDirty {
		*acPtr = rt.ActiveContactsToComponent()
		rt.ActiveContactsDirty = false
	}

	// --- 3. Writeback (Box2D -> ECS) ---
	wb := rt.WritebackScratch()
	for eid, triple := range s.bodies.All() {
		wb = append(wb, internal.WritebackEntry{
			ID:        eid,
			Transform: triple.A,
			Velocity:  triple.B,
			Body:      triple.C,
		})
	}

	rt.WritebackFromStepResults(rt.KeepWritebackScratch(wb))
}
