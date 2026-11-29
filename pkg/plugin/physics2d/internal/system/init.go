package system

import (
	"github.com/argus-labs/world-engine/pkg/cardinal"
	physicscomp "github.com/argus-labs/world-engine/pkg/plugin/physics2d/component"
	physicevent "github.com/argus-labs/world-engine/pkg/plugin/physics2d/event"
	"github.com/argus-labs/world-engine/pkg/plugin/physics2d/internal"
	"github.com/rotisserie/eris"
)

// Handles carries the registered Cardinal component and system-event handles used by physics
// systems. Binding them at plugin registration eliminates all per-tick registry lookups.
type Handles struct {
	Transform      cardinal.Component[physicscomp.Transform2D]
	Velocity       cardinal.Component[physicscomp.Velocity2D]
	Body           cardinal.Component[physicscomp.PhysicsBody2D]
	SingletonTag   cardinal.Component[physicscomp.PhysicsSingletonTag]
	ActiveContacts cardinal.Component[physicscomp.ActiveContacts]

	ContactBegin cardinal.SystemEvent[physicevent.ContactBeginEvent]
	ContactEnd   cardinal.SystemEvent[physicevent.ContactEndEvent]
	TriggerBegin cardinal.SystemEvent[physicevent.TriggerBeginEvent]
	TriggerEnd   cardinal.SystemEvent[physicevent.TriggerEndEvent]
}

// gatherRebuildEntries collects physics entities for reconcile/rebuild, appending into dst (reset
// to length 0 first) so callers reuse one buffer instead of re-growing a fresh slice every tick.
func gatherRebuildEntries(
	dst []internal.PhysicsRebuildEntry,
	bodies cardinal.TripleQuery[physicscomp.Transform2D, physicscomp.Velocity2D, physicscomp.PhysicsBody2D],
) []internal.PhysicsRebuildEntry {
	entries := dst[:0]

	for eid, triple := range bodies.All() {
		entries = append(entries, internal.PhysicsRebuildEntry{
			EntityID:    eid,
			Transform:   *triple.A,
			Velocity:    *triple.B,
			PhysicsBody: *triple.C,
		})
	}

	return entries
}

// InitPhysicsSystem runs once at world init: FullRebuildFromECS from current ECS entities.
type InitPhysicsSystem struct {
	rt        *internal.Runtime
	handles   Handles
	bodies    cardinal.TripleQuery[physicscomp.Transform2D, physicscomp.Velocity2D, physicscomp.PhysicsBody2D]
	singleton cardinal.PairQuery[physicscomp.PhysicsSingletonTag, physicscomp.ActiveContacts]
}

// NewInitPhysicsSystem returns the Init-phase system bound to rt and handles. The system creates
// the singleton entity (if absent), then builds the Box2D world and bodies from ECS.
func NewInitPhysicsSystem(rt *internal.Runtime, handles Handles) *InitPhysicsSystem {
	return &InitPhysicsSystem{
		rt:        rt,
		handles:   handles,
		bodies:    cardinal.Query3(handles.Transform, handles.Velocity, handles.Body),
		singleton: cardinal.Query2(handles.SingletonTag, handles.ActiveContacts).Exact(),
	}
}

func (s *InitPhysicsSystem) Run(w *cardinal.World) {
	rt := s.rt

	ensurePhysicsSingleton(w, s.singleton, s.handles.SingletonTag, s.handles.ActiveContacts)

	entries := rt.KeepRebuildEntriesScratch(
		gatherRebuildEntries(rt.RebuildEntriesScratch(), s.bodies))

	if err := rt.FullRebuildFromECS(rt.Gravity, entries); err != nil {
		panic(eris.Wrap(err, "physics2d: FullRebuildFromECS failed"))
	}
}
