package physics2d_test

import (
	"testing"

	"github.com/argus-labs/world-engine/pkg/box2d"
	"github.com/argus-labs/world-engine/pkg/cardinal"
	physics "github.com/argus-labs/world-engine/pkg/plugin/physics2d"
	"github.com/stretchr/testify/require"
)

// spawnTwoShapeBody registers an Init system that creates one static entity with two collider
// slots (box in slot 0, circle in slot 1) and returns a pointer to the assigned entity ID.
func spawnTwoShapeBody(w *cardinal.World) *cardinal.EntityID {
	entityID := new(cardinal.EntityID)

	w.RegisterSystem(funcSystem(func(w *cardinal.World) {
		row := w.Create[spawnArchetype]()
		row.Set(harnessTag{Role: "lookup"})
		row.Set(physics.Transform2D{Position: physics.Vec2{X: 1, Y: 2}})
		row.Set(physics.Velocity2D{})
		row.Set(newRigid(physics.BodyTypeStatic,
			physics.ColliderShape{
				ShapeType:    physics.ShapeTypeBox,
				HalfExtents:  physics.Vec2{X: 0.5, Y: 0.5},
				Density:      1,
				CategoryBits: 0xFFFF,
				MaskBits:     0xFFFF,
			},
			physics.ColliderShape{
				ShapeType:    physics.ShapeTypeCircle,
				Radius:       0.25,
				Density:      1,
				LocalOffset:  physics.Vec2{X: 1, Y: 0},
				CategoryBits: 0xFFFF,
				MaskBits:     0xFFFF,
			},
		))

		*entityID = row.ID()
	}), cardinal.WithPhase(cardinal.Init))

	return entityID
}

// TestLookup_BodyAndShapeIDsForSpawnedEntity checks the lookups resolve to the engine objects
// the reconciler actually created for the entity (verified through Box2D userdata).
func TestLookup_BodyAndShapeIDsForSpawnedEntity(t *testing.T) {
	t.Parallel()

	var entityID *cardinal.EntityID

	w, p := makeWorld(t, physics.Vec2{}, func(w *cardinal.World, _ *physics.Plugin) {
		entityID = spawnTwoShapeBody(w)
	})
	tickN(t, w, 3)

	engine := p.Engine()
	require.NotNil(t, engine, "world should exist after reconcile")

	bodyID, ok := p.BodyID(*entityID)
	require.True(t, ok, "spawned entity should have a body")
	require.Equal(t, *entityID, cardinal.EntityID(engine.BodyUserData(bodyID)),
		"body userdata should carry the entity id")
	require.Equal(t, 2, engine.BodyShapeCount(bodyID))

	shapeIDs, ok := p.ShapeIDs(*entityID)
	require.True(t, ok, "spawned entity should have shape ids")
	require.Len(t, shapeIDs, 2, "one shape id per collider slot")

	for slot, shapeID := range shapeIDs {
		require.Equal(t, bodyID, engine.ShapeBody(shapeID), "slot %d belongs to the entity body", slot)
		require.Equal(t, slot, int(uint32(engine.ShapeUserData(shapeID))),
			"shape userdata should carry the collider slot index")
	}
}

// TestLookup_UnknownAndDestroyedEntity checks both lookups report ok=false for entities the
// runtime does not track.
func TestLookup_UnknownAndDestroyedEntity(t *testing.T) {
	t.Parallel()

	var entityID *cardinal.EntityID

	w, p := makeWorld(t, physics.Vec2{}, func(w *cardinal.World, _ *physics.Plugin) {
		entityID = spawnTwoShapeBody(w)
	})
	tickN(t, w, 3)

	unknown := cardinal.EntityID(999_999)
	_, ok := p.BodyID(unknown)
	require.False(t, ok, "unknown entity has no body")
	shapeIDs, ok := p.ShapeIDs(unknown)
	require.False(t, ok, "unknown entity has no shapes")
	require.Nil(t, shapeIDs)

	require.True(t, w.Entity(*entityID).Destroy(), "Destroy(lookup entity)")
	tickN(t, w, 2)

	_, ok = p.BodyID(*entityID)
	require.False(t, ok, "destroyed entity should no longer resolve to a body")
	shapeIDs, ok = p.ShapeIDs(*entityID)
	require.False(t, ok, "destroyed entity should no longer resolve to shapes")
	require.Nil(t, shapeIDs)
}

// TestLookup_ShapeIDsReturnsCopy checks the caller cannot corrupt the runtime's own slice.
func TestLookup_ShapeIDsReturnsCopy(t *testing.T) {
	t.Parallel()

	var entityID *cardinal.EntityID

	w, p := makeWorld(t, physics.Vec2{}, func(w *cardinal.World, _ *physics.Plugin) {
		entityID = spawnTwoShapeBody(w)
	})
	tickN(t, w, 3)

	first, ok := p.ShapeIDs(*entityID)
	require.True(t, ok)
	require.Len(t, first, 2)

	original := make([]box2d.ShapeID, len(first))
	copy(original, first)

	zeroed := make([]box2d.ShapeID, len(first))
	require.NotEqual(t, zeroed, original, "shape ids should not already be zero values")
	copy(first, zeroed)

	second, ok := p.ShapeIDs(*entityID)
	require.True(t, ok)
	require.Equal(t, original, second, "mutating the returned slice must not affect the plugin")
}

// TestLookup_EngineNilBeforeInitAndAfterReset pins the Engine() lifetime contract that the
// lookups inherit.
func TestLookup_EngineNilBeforeInitAndAfterReset(t *testing.T) {
	t.Parallel()

	require.Nil(t, physics.NewPlugin(physics.Config{}).Engine())

	var entityID *cardinal.EntityID

	w, p := makeWorld(t, physics.Vec2{}, func(w *cardinal.World, p *physics.Plugin) {
		// Registered, but Init has not run yet.
		require.Nil(t, p.Engine(), "no world before the first reconcile")
		_, ok := p.BodyID(cardinal.EntityID(1))
		require.False(t, ok, "no lookups before the first reconcile")

		entityID = spawnTwoShapeBody(w)
	})

	tickN(t, w, 3)
	require.NotNil(t, p.Engine())

	p.Reset()
	require.Nil(t, p.Engine(), "no world after Reset")
	_, ok := p.BodyID(*entityID)
	require.False(t, ok, "no lookups after Reset")
	shapeIDs, ok := p.ShapeIDs(*entityID)
	require.False(t, ok)
	require.Nil(t, shapeIDs)
}
