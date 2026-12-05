package internal

import (
	"github.com/argus-labs/world-engine/pkg/box2d"
	"github.com/argus-labs/world-engine/pkg/cardinal"
	"github.com/argus-labs/world-engine/pkg/plugin/physics2d/component"
	"github.com/argus-labs/world-engine/pkg/plugin/physics2d/event"
	"github.com/argus-labs/world-engine/pkg/plugin/physics2d/query"
)

// trackedBody holds all derived Box2D handles and the reconciler shadow snapshot for one entity.
type trackedBody struct {
	bodyID box2d.BodyID
	// shapes is indexed by ColliderShape slot. Chain slots hold a null ShapeID because chains are
	// tracked in chains and skipped by per-shape mutable setters.
	shapes []box2d.ShapeID
	chains []box2d.ChainID
	shadow shadowState
}

// contactPairKey identifies a unique fixture-pair contact. Always normalized so that
// (entityA, shapeIndexA) < (entityB, shapeIndexB) lexicographically.
type contactPairKey struct {
	entityA     cardinal.EntityID
	shapeIndexA int
	entityB     cardinal.EntityID
	shapeIndexB int
}

// contactPairInfo stores metadata for an active contact pair. filterA/filterB correspond to
// (entityA, shapeIndexA) and (entityB, shapeIndexB) after normalization, and normal points from
// the entityA shape to the entityB shape. Manifold fields are best-effort from the last live
// sample (not serialized to snapshots).
type contactPairInfo struct {
	isSensor    bool
	filterA     event.FixtureFilterBits
	filterB     event.FixtureFilterBits
	normal      component.Vec2
	normalValid bool
	point       component.Vec2
	pointValid  bool
}

// Runtime owns derived physics state for one Cardinal world instance. ECS remains
// authoritative; this struct is disposable and rebuilt from components when needed.
//
// One Runtime belongs to exactly one physics2d.Plugin instance. The pure-Go Box2D backend is
// per-instance state, so multiple live Runtimes in one process simulate independently.
type Runtime struct {
	// world is the pure-Go Box2D world owned by this runtime. Nil until the first
	// fullRebuildFromECS and after Reset.
	world *box2d.World

	// bodies maps tracked Cardinal entity IDs to their Box2D body, shapes, chains, and shadow.
	bodies map[cardinal.EntityID]*trackedBody

	// Simulation configuration preserved across Reset.
	gravity      component.Vec2
	fixedDT      float64
	subStepCount int
	workers      int

	// reconcileFailed tracks entity IDs whose reconcile failed in the most recent per-entity
	// reconcile pass, so writeback can skip them and leave their pending ECS edits intact for the
	// next reconcile attempt. Cleared once a reconcile pass starts its entry loop, and by
	// fullRebuildFromECS/Reset; nil-world and duplicate-ID early returns leave it untouched.
	reconcileFailed map[cardinal.EntityID]struct{}

	// pendingEndEvents holds End events synthesized during reconcile when a body or its fixtures
	// are destroyed while touching. They are emitted before the step's own Box2D events.
	pendingEndEvents []contactEvent

	// needsRebuildDiff is true after construction, Reset, and fullRebuildFromECS until the first
	// post-rebuild step runs. On that step, activeContacts is loaded from the ECS singleton,
	// persisted contact bodies are woken, and live contacts are diffed against the baseline
	// instead of draining raw Box2D events (which would replay every existing overlap).
	needsRebuildDiff bool

	// activeContacts is the in-memory working copy of which Begin events have been emitted
	// without a matching End. Loaded from the ECS singleton on the first post-rebuild step.
	activeContacts map[contactPairKey]contactPairInfo

	// ---------------------------------------------------------------------
	// Per-tick scratch. RULE: every buffer reused across ticks lives here, not
	// in a caller's closure, so Reset() can drop it and so nothing holds ECS
	// refs or component memory past the tick that gathered them. Slice scratch
	// is truncated with clearScratchTail, never a bare [:0], because the tail
	// beyond the new length keeps whatever it last held alive.
	// ---------------------------------------------------------------------

	// castScratch and overlapScratch are reusable query callback contexts. Box2D
	// callbacks take their context as `any`, so a stack local would be heap
	// allocated on every Raycast/CircleSweep/OverlapAABB call. See query.go.
	castScratch    castHit
	overlapScratch overlapCollector

	// wakeOrderScratch sorts the post-rebuild wake set.
	wakeOrderScratch []cardinal.EntityID

	// overlapHitsScratch accumulates OverlapAABB hits across calls so the append growth ladder
	// is paid once; the caller-owned result is then allocated once at the final size.
	overlapHitsScratch []query.AABBOverlapHit

	// overlapProxyScratch is the query-box proxy handed to World.OverlapShape.
	overlapProxyScratch box2d.ShapeProxy

	// entriesScratch backs the per-tick ECS gather sorted in place for rebuild and reconcile.
	entriesScratch []physicsEntry

	// reconcileErrsScratch backs the per-entity error slice joined in reconcileFromECS.
	reconcileErrsScratch []error

	// liveContactsScratch and contactDataScratch are reused by gatherLiveContactsInto.
	liveContactsScratch map[contactPairKey]contactPairInfo
	contactDataScratch  []box2d.ContactData

	// seenContactsScratch stamps contact indices already folded into the current gather,
	// discarding the second endpoint before it pays for two shapeIdentity resolutions. Indexed
	// by the contact's packed index1; a slot counts as seen only when it holds gatherEpoch.
	seenContactsScratch []uint32
	gatherEpoch         uint32
}

// clearScratchTail zeroes the unused capacity of a reused gather buffer so elements past the new
// length do not keep component values or references alive across ticks.
func clearScratchTail[T any](s []T) []T {
	clear(s[len(s):cap(s)])
	return s
}

// defaultFixedDT is the step size used when a non-positive fixedDT is supplied (60 Hz).
const defaultFixedDT = 1.0 / 60.0

// defaultSubStepCount is the solver sub-step count used when a non-positive subSteps is supplied.
const defaultSubStepCount = 4

// NewRuntime returns an empty runtime with the given simulation parameters. Non-positive fixedDT
// or subSteps fall back to 60 Hz / 4 sub-steps. workers is clamped to [0, box2d.MaxWorkers].
func NewRuntime(gravity component.Vec2, fixedDT float64, subSteps, workers int) *Runtime {
	if fixedDT <= 0 {
		fixedDT = defaultFixedDT
	}

	if subSteps <= 0 {
		subSteps = defaultSubStepCount
	}

	// Clamp like the other knobs: box2d.NewWorld panics outside [0, MaxWorkers], and a plugin
	// misconfiguration must not crash the first tick's world rebuild.
	if workers < 0 {
		workers = 0
	}

	if workers > box2d.MaxWorkers {
		workers = box2d.MaxWorkers
	}

	return &Runtime{
		gravity:          gravity,
		fixedDT:          fixedDT,
		subStepCount:     subSteps,
		workers:          workers,
		bodies:           make(map[cardinal.EntityID]*trackedBody),
		reconcileFailed:  make(map[cardinal.EntityID]struct{}),
		needsRebuildDiff: true,
	}
}

// Reset drops all derived physics state on this runtime, returning it to the state of a freshly
// constructed Runtime. If a Box2D world exists, it is destroyed first. Simulation parameters
// (gravity, fixedDT, subStepCount, workers) are preserved.
func (rt *Runtime) Reset() {
	if rt.world != nil {
		rt.world.Destroy()
		rt.world = nil
	}

	rt.bodies = make(map[cardinal.EntityID]*trackedBody)
	rt.reconcileFailed = make(map[cardinal.EntityID]struct{})
	rt.pendingEndEvents = nil
	rt.needsRebuildDiff = true
	rt.activeContacts = nil
	rt.entriesScratch = nil
	rt.reconcileErrsScratch = nil
	rt.liveContactsScratch = nil
	rt.contactDataScratch = nil
	rt.seenContactsScratch = nil
	rt.wakeOrderScratch = nil
	rt.overlapHitsScratch = nil
	rt.gatherEpoch = 0
}

// Engine returns the underlying Box2D world, or nil when no world exists.
func (rt *Runtime) Engine() *box2d.World {
	return rt.world
}

// BodyIDOf returns the Box2D body ID tracked for entityID and whether one exists.
func (rt *Runtime) BodyIDOf(entityID cardinal.EntityID) (box2d.BodyID, bool) {
	if rt.world == nil {
		return box2d.BodyID{}, false
	}

	tb, ok := rt.bodies[entityID]
	if !ok {
		return box2d.BodyID{}, false
	}

	return tb.bodyID, true
}

// ShapeIDsOf returns a copy of the per-collider-slot shape IDs tracked for entityID and whether
// any exist. The copy keeps callers from mutating the runtime's own slice.
func (rt *Runtime) ShapeIDsOf(entityID cardinal.EntityID) ([]box2d.ShapeID, bool) {
	if rt.world == nil {
		return nil, false
	}

	tb, ok := rt.bodies[entityID]
	if !ok {
		return nil, false
	}

	out := make([]box2d.ShapeID, len(tb.shapes))
	copy(out, tb.shapes)

	return out, true
}

// removeEntity destroys the Box2D body for entityID, removes its tracking entry, and prunes any
// persisted active-contact pairs involving it (synthesizing pending End events when activeContacts
// is populated). No-op if the entity is not tracked.
func (rt *Runtime) removeEntity(entityID cardinal.EntityID) {
	tb, ok := rt.bodies[entityID]
	if !ok {
		return
	}

	if rt.world != nil {
		rt.world.DestroyBody(tb.bodyID)
	}

	delete(rt.bodies, entityID)
	rt.pruneActiveContactsInvolvingEntity(entityID)
}
