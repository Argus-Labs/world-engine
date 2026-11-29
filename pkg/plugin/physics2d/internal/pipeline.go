package internal

import (
	"errors"

	"github.com/argus-labs/world-engine/pkg/cardinal"
	"github.com/argus-labs/world-engine/pkg/plugin/physics2d/component"
	"github.com/rotisserie/eris"
)

// physicsBodyRow matches entities that participate in 2D physics (ECS authoritative).
type physicsBodyRow struct {
	Transform   component.Transform2D
	Velocity    component.Velocity2D
	PhysicsBody component.PhysicsBody2D
}

// physicsSingletonRow is the exact archetype of the plugin singleton (ActiveContacts).
type physicsSingletonRow struct {
	Tag            component.PhysicsSingletonTag
	ActiveContacts component.ActiveContacts
}

// InitSystem runs once at world init: ensures the plugin singleton exists and builds the Box2D
// world from current ECS entities.
type InitSystem struct {
	rt *Runtime
}

// NewInitSystem returns the Init-phase system bound to rt.
func NewInitSystem(rt *Runtime) *InitSystem {
	return &InitSystem{rt: rt}
}

// Run creates the singleton entity (if absent) and rebuilds the Box2D world from ECS.
func (s *InitSystem) Run(w *cardinal.World) {
	rt := s.rt

	ensurePhysicsSingleton(w.Exact[physicsSingletonRow]())

	entries := rt.gatherEntries(w.Contains[physicsBodyRow]())
	if err := rt.fullRebuildFromECS(entries); err != nil {
		panic(eris.Wrap(err, "physics2d: fullRebuildFromECS failed"))
	}
}

// PipelineSystem runs the full physics pipeline atomically on PreUpdate:
// reconcile -> step + flush contacts -> writeback.
// Combining all three phases into one system guarantees the scheduler cannot interleave game
// logic between them, while contact/trigger system events stay visible for the rest of the tick.
type PipelineSystem struct {
	rt *Runtime
}

// NewPipelineSystem returns the atomic PreUpdate physics pipeline bound to rt.
func NewPipelineSystem(rt *Runtime) *PipelineSystem {
	return &PipelineSystem{rt: rt}
}

// Run reconciles ECS into Box2D (or rebuilds after Reset), steps the simulation, flushes contact
// and trigger system events, persists ActiveContacts if dirty, and writes poses/velocities back.
func (s *PipelineSystem) Run(w *cardinal.World) {
	rt := s.rt

	singleton := ensurePhysicsSingleton(w.Exact[physicsSingletonRow]())
	bodies := w.Contains[physicsBodyRow]()
	entries := rt.gatherEntries(bodies)

	if rt.world == nil {
		if err := rt.fullRebuildFromECS(entries); err != nil {
			w.Logger().Error().Err(err).Msg("physics2d: fullRebuildFromECS failed (nil world recovery)")
		}

		return
	}

	if err := rt.reconcileFromECS(entries); err != nil {
		w.Logger().Error().Err(err).Msg("physics2d: reconcileFromECS failed")
	}

	rt.stepAndFlush(w, singleton)
	rt.writeback(bodies.Iter())
}

// ensurePhysicsSingleton returns the plugin singleton entity, creating it if absent. Called from
// both Init and PreUpdate so snapshot restore (which may overwrite ECS after Init) still has
// persisted ActiveContacts storage before the first physics step.
func ensurePhysicsSingleton(singleton cardinal.Search) cardinal.Entity {
	ent, err := singleton.Iter().Single()
	if err == nil {
		return ent
	}

	if errors.Is(err, cardinal.ErrSingleMultipleResult) {
		panic(eris.New("physics2d: more than one physics singleton entity (PhysicsSingletonTag)"))
	}

	if !errors.Is(err, cardinal.ErrSingleNoResult) {
		panic(eris.Wrap(err, "physics2d: singleton.Iter().Single()"))
	}

	return singleton.Create()
}

// gatherEntries collects physics archetype rows into rt.entriesScratch so rebuild and reconcile
// reuse one buffer without reallocating each tick, clearing the unused tail so destroyed entities'
// component memory is not pinned past this tick.
func (rt *Runtime) gatherEntries(bodies cardinal.Search) []physicsEntry {
	entries := rt.entriesScratch[:0]

	for row := range bodies.Iter() {
		entries = append(entries, physicsEntry{
			entityID:    row.ID(),
			transform:   row.Get[component.Transform2D](),
			velocity:    row.Get[component.Velocity2D](),
			physicsBody: row.Get[component.PhysicsBody2D](),
		})
	}

	rt.entriesScratch = clearScratchTail(entries)

	return entries
}
