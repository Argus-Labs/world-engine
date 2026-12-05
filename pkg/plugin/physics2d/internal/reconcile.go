package internal

import (
	"cmp"
	"errors"
	"fmt"
	"slices"

	"github.com/argus-labs/world-engine/pkg/box2d"
	"github.com/argus-labs/world-engine/pkg/cardinal"
	"github.com/argus-labs/world-engine/pkg/plugin/physics2d/component"
)

// reconcileFromECS incrementally syncs the Box2D world from authoritative ECS entries using
// shadow-copy diffing. Entries are sorted in place by EntityID; duplicate IDs are an error.
//
// Structural vs mutable changes:
//
//   - Structural: shape count/order, per-shape type, IsSensor (immutable in Box2D v3), local
//     offset/rotation, or geometry (radius, half-extents, vertices, chain points, edges,
//     capsules). Handled by destroying all shapes on the body and re-attaching from ECS.
//
//   - Mutable: body transform, linear/angular velocity, body type/damping/gravity scale/flags,
//     and per-shape friction, restitution, density, and filter (category, mask, group). Applied
//     in place without recreating shapes.
//
// After world and duplicate-ID validation, every entry is attempted. Per-entity errors are
// joined and returned for the pipeline to log, and failed entities are recorded in
// reconcileFailed so writeback skips them and leaves their pending ECS edits intact.
func (rt *Runtime) reconcileFromECS(entries []physicsEntry) error {
	if rt.world == nil {
		return errors.New("physics2d: reconcile requires a live world (run fullRebuildFromECS first)")
	}

	if err := sortAndCheckDuplicateIDs(entries, "reconcile"); err != nil {
		return err
	}

	rt.destroyOrphanBodies(entries)
	clear(rt.reconcileFailed)

	errs := rt.reconcileErrsScratch[:0]
	for _, e := range entries {
		if err := rt.reconcileOneEntry(e); err != nil {
			rt.reconcileFailed[e.entityID] = struct{}{}

			errs = append(errs, err)
		}
	}

	joined := errors.Join(errs...)
	// Drop references to per-entity errors so the scratch backing array does not pin messages
	// past this tick (see Runtime scratch RULE).
	clear(errs)
	rt.reconcileErrsScratch = clearScratchTail(errs)

	return joined
}

// destroyOrphanBodies removes tracked entities not present in sorted (in EntityID order).
func (rt *Runtime) destroyOrphanBodies(sorted []physicsEntry) {
	var orphans []cardinal.EntityID

	for id := range rt.bodies {
		if !sortedEntriesContainID(sorted, id) {
			orphans = append(orphans, id)
		}
	}

	slices.SortFunc(orphans, cmp.Compare)

	for _, id := range orphans {
		rt.removeEntity(id)
	}
}

// sortedEntriesContainID reports whether an EntityID-sorted entries slice contains id.
// Index-based binary search touches only EntityID rather than copying whole physicsEntry values.
func sortedEntriesContainID(sorted []physicsEntry, id cardinal.EntityID) bool {
	lo, hi := 0, len(sorted)
	for lo < hi {
		mid := lo + (hi-lo)/2
		if sorted[mid].entityID < id {
			lo = mid + 1
		} else {
			hi = mid
		}
	}

	return lo < len(sorted) && sorted[lo].entityID == id
}

// reconcileOneEntry creates a body if missing, no-ops if shadow matches live ECS, else validates
// once and patches the existing body in place.
func (rt *Runtime) reconcileOneEntry(e physicsEntry) error {
	tb, exists := rt.bodies[e.entityID]
	if !exists {
		if err := rt.createBodyWithCollider(e); err != nil {
			return fmt.Errorf("physics2d: entity %v: %w", e.entityID, err)
		}

		return nil
	}

	paramsDiff := tb.shadow.bodyParamsDiffer(e.physicsBody)
	transformDiff := tb.shadow.transformDiffer(e.transform)
	velDiff := tb.shadow.velocityDiffer(e.velocity)
	sDiff := classifyShapeDiff(tb.shadow.physicsBody.Shapes, e.physicsBody.Shapes)

	if !paramsDiff && !transformDiff && !velDiff && sDiff == shapesUnchanged {
		return nil
	}

	if err := validateEntry(e); err != nil {
		return fmt.Errorf("physics2d: entity %v: %w", e.entityID, err)
	}

	if err := rt.reconcileExistingBody(tb, e, paramsDiff, transformDiff, sDiff); err != nil {
		return fmt.Errorf("physics2d: entity %v: %w", e.entityID, err)
	}

	tb.shadow = newShadowState(e.transform, e.velocity, e.physicsBody)

	return nil
}

// reconcileExistingBody applies validated component diffs to tb's live Box2D body.
func (rt *Runtime) reconcileExistingBody(
	tb *trackedBody,
	e physicsEntry,
	paramsDiff, transformDiff bool,
	sDiff shapeDiff,
) error {
	prev := tb.shadow
	bodyID := tb.bodyID

	if paramsDiff {
		rt.applyBodyParamsInPlace(bodyID, e.physicsBody, prev.physicsBody.Awake)
	}

	// For Static and Manual bodies, ECS owns the pose and writeback never copies Box2D back to
	// ECS. Always push Transform2D so a body that drifted in Box2D during a failed-reconcile
	// window (leaving shadow equal to ECS) snaps back once ECS takes over its pose.
	forcePoseSync := e.physicsBody.BodyType == component.BodyTypeManual ||
		e.physicsBody.BodyType == component.BodyTypeStatic
	if forcePoseSync || transformDiff {
		rt.world.SetBodyTransform(bodyID,
			box2d.Vec2{X: e.transform.Position.X, Y: e.transform.Position.Y},
			box2d.MakeRot(e.transform.Rotation))
		// SetBodyTransform deliberately does not wake, so a teleport onto a sleeping island
		// would raise no contact events. Wake the moved body unless this same tick explicitly
		// wrote Awake=false, which is intent and wins.
		if transformDiff {
			explicitSleep := prev.physicsBody.Awake && !e.physicsBody.Awake
			if !explicitSleep {
				rt.world.SetBodyAwake(bodyID, true)
			}
		}
	}

	switch sDiff {
	case shapesUnchanged:
	case shapesMutableOnly:
		rt.applyMutableShapeFixtures(tb, prev.physicsBody.Shapes, e.physicsBody.Shapes)
	case shapesStructural:
		rt.destroyAllShapes(tb)

		if err := rt.attachColliderFixtures(tb, e.physicsBody.Shapes); err != nil {
			rt.removeEntity(e.entityID)
			return err
		}

		rt.pruneActiveContactsInvolvingEntity(e.entityID)
	}

	// Push velocity whenever Box2D's effective velocity changed — covering direct Velocity2D
	// edits as well as transitions into/out of Static, Manual, or FixedRotation so incremental
	// reconcile agrees with fullRebuildFromECS. For BodyTypeManual, always push zero so a body
	// that drifted in Box2D during a failed-reconcile window (leaving shadow at zero) cannot keep
	// drifting once ECS takes over its pose.
	//
	// A body re-enabled this tick restarts at zero velocity in Box2D: EnableBody transfers it
	// into the awake set with identityBodyState, discarding any velocity it held before disable.
	// Writeback skips velocity for inactive bodies (see writeback), so the gameplay Velocity2D
	// survives the disabled period in the shadow; on this tick effectiveBox2DVelocity reports
	// "no change" and the push would be skipped, leaving Box2D at zero. Force the push so the
	// authored velocity takes effect when the body resumes — the same reasoning as the
	// untracked-type transition, for a body whose velocity Box2D stopped tracking because it
	// was disabled rather than because its type was untracked.
	prevLin, prevAng := effectiveBox2DVelocity(prev.physicsBody, prev.velocity)
	lin, ang := effectiveBox2DVelocity(e.physicsBody, e.velocity)
	forceManualZero := e.physicsBody.BodyType == component.BodyTypeManual
	enabledThisTick := !prev.physicsBody.Active && e.physicsBody.Active

	if forceManualZero || lin != prevLin || enabledThisTick {
		rt.world.SetBodyLinearVelocity(bodyID, lin)
	}

	if forceManualZero || ang != prevAng || enabledThisTick {
		rt.world.SetBodyAngularVelocity(bodyID, ang)
	}

	return nil
}

// applyBodyParamsInPlace sets body type, damping, gravity scale, and body flags in place.
// A param change that left Awake untouched counts as a disturbance and wakes the body.
func (rt *Runtime) applyBodyParamsInPlace(bodyID box2d.BodyID, pb component.PhysicsBody2D, prevAwake bool) {
	rt.world.SetBodyType(bodyID, mapBodyType(pb.BodyType))
	rt.world.SetBodyLinearDamping(bodyID, pb.LinearDamping)
	rt.world.SetBodyAngularDamping(bodyID, pb.AngularDamping)
	rt.world.SetBodyGravityScale(bodyID, pb.GravityScale)
	rt.setBodyEnabled(bodyID, pb.Active)
	rt.world.SetBodyBullet(bodyID, pb.Bullet)
	rt.setFixedRotation(bodyID, pb.FixedRotation)
	rt.world.EnableBodySleep(bodyID, pb.SleepingAllowed)

	awake := pb.Awake
	if pb.Awake == prevAwake {
		awake = true
	}

	rt.world.SetBodyAwake(bodyID, awake)
}

// setBodyEnabled enables or disables the body only when the state actually changes.
func (rt *Runtime) setBodyEnabled(bodyID box2d.BodyID, enabled bool) {
	switch {
	case enabled && !rt.world.IsBodyEnabled(bodyID):
		rt.world.EnableBody(bodyID)
	case !enabled && rt.world.IsBodyEnabled(bodyID):
		rt.world.DisableBody(bodyID)
	}
}

// setFixedRotation toggles the angular-Z motion lock, preserving the linear locks.
func (rt *Runtime) setFixedRotation(bodyID box2d.BodyID, flag bool) {
	locks := rt.world.BodyMotionLocks(bodyID)
	locks.AngularZ = flag
	rt.world.SetBodyMotionLocks(bodyID, locks)
}

// applyMutableShapeFixtures updates friction, restitution, density, and filter per shape index in
// place for pre-validated shapes whose structure matches prev.
func (rt *Runtime) applyMutableShapeFixtures(tb *trackedBody, prev, live shapeSlice) {
	slots := tb.shapes

	var densityTouched bool

	for i, sh := range live.All() {
		prevShape := prev.At(i)
		if colliderShapeMutableFieldsEqual(prevShape, sh) {
			continue
		}

		if prevShape.Density != sh.Density {
			densityTouched = true
		}

		// Chain slots hold a null ShapeID and are skipped by per-shape mutable setters.
		if i >= len(slots) || slots[i].IsNull() {
			continue
		}

		sid := slots[i]
		rt.world.SetShapeFriction(sid, sh.Friction)
		rt.world.SetShapeRestitution(sid, sh.Restitution)
		rt.world.SetShapeDensity(sid, sh.Density, true)
		rt.world.SetShapeFilter(sid, box2d.Filter{
			CategoryBits: sh.CategoryBits,
			MaskBits:     sh.MaskBits,
			GroupIndex:   int(sh.GroupIndex),
		})
	}

	if densityTouched {
		rt.world.ApplyBodyMassFromShapes(tb.bodyID)
	}
}
