package physics2d_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/pkg/next/cardinal/cardinaltest"
	physics "github.com/argus-labs/world-engine/pkg/next/cardinal/physics2d"
)

// TestReconcileErrorDoesNotSkipLaterEntities_Pipeline drives the whole step through the harness.
// When entity A (the lower entity) stops passing Validate, entity B (the higher one) must still be
// synced, stepped and written back. A has no body while it is invalid, so nothing writes its
// components: the teleport the game made stays in the table, and repairing A brings it back into
// the simulation from there.
func TestReconcileErrorDoesNotSkipLaterEntities_Pipeline(t *testing.T) {
	t.Parallel()

	h := newWorld(t)
	a := h.spawn("a", 0, 50, body(physics.BodyTypeDynamic, miscUnitBox()))
	b := h.spawn("b", 100, 50, body(physics.BodyTypeDynamic, miscUnitBox()))
	require.Less(t, a, b, "entity A must sort before entity B")

	// Settle a few ticks so both bodies exist and simulate normally.
	h.tickN(3)
	require.Less(t, h.pos(a).Y, 50.0)
	require.Less(t, h.pos(b).Y, 50.0)

	// Break A (no shapes) with a pending teleport, and teleport B.
	h.setPos(a, 50, 7)
	cardinaltest.Set(h.w, a, body(physics.BodyTypeDynamic))
	h.setPos(b, 200, 200)

	frozen := miscMotionBits(h, a)

	h.tick()

	engine := miscEngineBodies(h, a, b)
	assert.False(t, engine[0].Exists, "A has no body while its components are invalid")
	assert.Contains(t, engine[0].Rejected, "shapes", "A is rejected for its empty shape list")
	assert.True(t, engine[1].Exists, "B keeps its body")
	assert.Empty(t, engine[1].Rejected)

	trA := h.transform(a)
	require.InDelta(t, 50, trA.Position.X, 0, "A's X stays at the pending teleport: %v", trA)
	require.InDelta(t, 7, trA.Position.Y, 0, "A's Y stays at the pending teleport, nothing writes it: %v", trA)

	trB := h.transform(b)
	require.InDelta(t, 200, trB.Position.X, 1e-9, "B's X teleported, the sync went on past A: %v", trB)
	require.Less(t, trB.Position.Y, 200.0, "B fell from its teleport, the write-back ran for B: %v", trB)

	// However long A stays invalid, its rows stay exactly as the game left them.
	h.tickN(5)
	require.Equal(t, frozen, miscMotionBits(h, a), "nothing writes the components of an entity without a body")

	// Repair A: a valid collider again, with the teleport still pending.
	cardinaltest.Set(h.w, a, body(physics.BodyTypeDynamic, miscUnitBox()))
	h.tick()

	repaired := miscEngineBodyOf(h, a)
	require.True(t, repaired.Exists, "A is simulated again once repaired")
	assert.Empty(t, repaired.Rejected)

	trA = h.transform(a)
	require.InDelta(t, 50, trA.Position.X, 1e-9, "A's X is the teleport's X after the repair: %v", trA)
	require.Less(t, trA.Position.Y, 7.0, "A fell from the teleport after the repair: %v", trA)
}
