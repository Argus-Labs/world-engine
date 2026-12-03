package physics2d

import (
	"cmp"
	"fmt"
	"slices"

	"github.com/argus-labs/world-engine/pkg/box2d"
	"github.com/argus-labs/world-engine/pkg/cardinal"
	"github.com/argus-labs/world-engine/pkg/plugin/physics2d/component"
)

// physicsEntry is one entity's authoritative physics components as read from ECS.
type physicsEntry struct {
	entityID    cardinal.EntityID
	transform   component.Transform2D
	velocity    component.Velocity2D
	physicsBody component.PhysicsBody2D
}

// sortAndCheckDuplicateIDs sorts entries in place by EntityID and returns an error if any ID
// appears more than once.
func sortAndCheckDuplicateIDs(entries []physicsEntry, op string) error {
	slices.SortFunc(entries, func(a, b physicsEntry) int {
		return cmp.Compare(a.entityID, b.entityID)
	})

	for i := 1; i < len(entries); i++ {
		if entries[i].entityID == entries[i-1].entityID {
			return fmt.Errorf("physics2d: duplicate entity_id %v in %s entries", entries[i].entityID, op)
		}
	}

	return nil
}

// fullRebuildFromECS replaces all derived physics state in one deterministic pass: replaces any
// existing Box2D world with a fresh one, recreates bodies and shapes from entries in EntityID
// order, and arms needsRebuildDiff so the next step diffs live contacts against the persisted
// ActiveContacts component.
//
// Entries are sorted in place. On any creation error, bodies created in this pass are destroyed
// and rt.bodies is left empty.
func (rt *runtime) fullRebuildFromECS(entries []physicsEntry) error {
	if err := sortAndCheckDuplicateIDs(entries, "rebuild"); err != nil {
		return err
	}

	// Drop active contacts without synthesizing Ends; the post-rebuild diff will derive
	// transitions from the ECS singleton.
	rt.activeContacts = nil
	rt.pendingEndEvents = rt.pendingEndEvents[:0]
	rt.needsRebuildDiff = true
	clear(rt.reconcileFailed)
	clear(rt.bodies)

	if rt.world != nil {
		rt.world.Destroy()
	}

	def := box2d.DefaultWorldDef()
	def.Gravity = box2d.Vec2{X: rt.gravity.X, Y: rt.gravity.Y}
	// Deterministic across worker counts: byte-identical results for every value, so worlds
	// rebuilt under different Workers settings replay identically (see pkg/box2d/worker_pool.go).
	def.WorkerCount = rt.workers
	rt.world = box2d.NewWorld(&def)

	for i, e := range entries {
		if err := rt.createBodyWithCollider(e); err != nil {
			for _, created := range entries[:i] {
				rt.removeEntity(created.entityID)
			}

			return fmt.Errorf("physics2d: entity %v: %w", e.entityID, err)
		}
	}

	return nil
}
