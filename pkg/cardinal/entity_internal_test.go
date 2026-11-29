package cardinal

import (
	"testing"

	"github.com/argus-labs/world-engine/pkg/cardinal/internal/ecs"
	"github.com/argus-labs/world-engine/pkg/testutils"
	cardinalv1 "github.com/argus-labs/world-engine/proto/gen/go/worldengine/cardinal/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

type testHandles struct {
	w *World
	a Component[testutils.ComponentA]
	b Component[testutils.ComponentB]
}

func newEntityTestWorld(t *testing.T) testHandles {
	t.Helper()

	w := &World{world: ecs.NewWorld()}

	return testHandles{
		w: w,
		a: w.RegisterComponent[testutils.ComponentA](),
		b: w.RegisterComponent[testutils.ComponentB](),
	}
}

func TestEntity_ComponentLifecycle(t *testing.T) {
	t.Parallel()

	h := newEntityTestWorld(t)
	eid := h.w.Create()
	h.a.Set(eid, testutils.ComponentA{})
	require.True(t, h.w.Alive(eid))
	assert.Equal(t, testutils.ComponentA{}, *h.a.MustGet(eid))
	assert.False(t, h.b.Has(eid))

	// Direct in-place mutation via *T requires no Set call.
	ptr := h.a.Set(eid, testutils.ComponentA{X: 12, Y: 34})
	ptr.X = 99
	assert.Equal(t, testutils.ComponentA{X: 99, Y: 34}, *h.a.MustGet(eid))

	// Attaching and removing another component preserves pointer stability of A.
	h.b.Set(eid, testutils.ComponentB{ID: 7, Label: "added", Enabled: true})
	require.True(t, h.b.Has(eid))
	assert.Equal(t, testutils.ComponentB{ID: 7, Label: "added", Enabled: true}, *h.b.MustGet(eid))

	ptr.Y = 55
	assert.Equal(t, testutils.ComponentA{X: 99, Y: 55}, *h.a.MustGet(eid))

	h.b.Remove(eid)
	assert.False(t, h.b.Has(eid))

	_, ok := h.b.Get(eid)
	assert.False(t, ok)
	require.Panics(t, func() { h.b.MustGet(eid) })

	// Removing an already absent component on a live entity is a no-op.
	h.b.Remove(eid)
	assert.False(t, h.b.Has(eid))

	// Unregistered component lookup panics.
	require.Panics(t, func() { h.w.Component[testutils.ComponentC]() })

	require.True(t, h.w.Destroy(eid))
	assert.False(t, h.w.Alive(eid))
	assert.False(t, h.a.Has(eid))
	assert.False(t, h.w.Destroy(eid))

	_, ok = h.a.Get(eid)
	assert.False(t, ok)
	require.Panics(t, func() { h.a.MustGet(eid) })
	require.Panics(t, func() { h.a.Set(eid, testutils.ComponentA{}) })
	require.Panics(t, func() { h.a.Remove(eid) })
}

func TestEntity_WorldIsolationAndSnapshotRestore(t *testing.T) {
	t.Parallel()

	worldA, worldB := newEntityTestWorld(t), newEntityTestWorld(t)
	a := worldA.w.Create()
	b := worldB.w.Create()
	require.Equal(t, a, b, "numeric IDs are local to a world")
	worldA.a.Set(a, testutils.ComponentA{X: 10})
	worldB.a.Set(b, testutils.ComponentA{X: 20})
	assert.Equal(t, testutils.ComponentA{X: 10}, *worldA.a.MustGet(a))
	assert.Equal(t, testutils.ComponentA{X: 20}, *worldB.a.MustGet(b))

	// Restore into a newly registered world; existing handle sees the restored state.
	restored := newEntityTestWorld(t)

	var stateAProto cardinalv1.WorldState
	require.NoError(t, proto.Unmarshal(worldA.w.world.EncodeState(nil), &stateAProto))
	require.NoError(t, restored.w.world.FromProto(&stateAProto))
	require.True(t, restored.w.Alive(a))
	assert.Equal(t, testutils.ComponentA{X: 10}, *restored.a.MustGet(a))
	restored.a.MustGet(a).X = 30
	assert.Equal(t, testutils.ComponentA{X: 10}, *worldA.a.MustGet(a))
	require.True(t, worldA.w.Destroy(a))
	assert.True(t, restored.w.Alive(a))
	assert.True(t, worldB.w.Alive(b))
}

func TestEntity_QueriesAndModifiers(t *testing.T) {
	t.Parallel()

	h := newEntityTestWorld(t)
	c := h.w.RegisterComponent[testutils.ComponentC]()

	e1 := h.w.Create()
	h.a.Set(e1, testutils.ComponentA{X: 1})
	h.b.Set(e1, testutils.ComponentB{ID: 10})

	e2 := h.w.Create()
	h.a.Set(e2, testutils.ComponentA{X: 2})
	h.b.Set(e2, testutils.ComponentB{ID: 20})
	c.Set(e2, testutils.ComponentC{Counter: 77})

	e3 := h.w.Create()
	h.a.Set(e3, testutils.ComponentA{X: 3})

	// PairQuery matches e1 and e2, allows in-place mutation.
	ab := Query2(h.a, h.b)
	assert.Equal(t, 2, ab.Count())

	var visited []EntityID

	for eid, pair := range ab.All() {
		pair.A.X += 100
		pair.B.ID += 1

		visited = append(visited, eid)
	}

	assert.Equal(t, []EntityID{e1, e2}, visited)
	assert.InDelta(t, 101.0, h.a.MustGet(e1).X, 0)
	assert.Equal(t, uint64(11), h.b.MustGet(e1).ID)
	assert.InDelta(t, 102.0, h.a.MustGet(e2).X, 0)
	assert.Equal(t, uint64(21), h.b.MustGet(e2).ID)

	// Without / Exact modifiers return copies without mutating ab.
	abWithoutC := ab.Without(c)
	assert.Equal(t, 2, ab.Count())
	assert.Equal(t, 1, abWithoutC.Count())

	singleID, pa, pb, err := abWithoutC.Single()
	require.NoError(t, err)
	assert.Equal(t, e1, singleID)
	assert.InDelta(t, 101.0, pa.X, 0)
	assert.Equal(t, uint64(11), pb.ID)

	exactID, _, _, err := ab.Exact().Single()
	require.NoError(t, err)
	assert.Equal(t, e1, exactID)

	withCID, _, _, err := ab.With(c).Single()
	require.NoError(t, err)
	assert.Equal(t, e2, withCID)

	// Query3 / QuadQuery / EntityQuery.
	abc := Query3(h.a, h.b, c)
	assert.Equal(t, 1, abc.Count())

	gA, gB, gC, ok := abc.Get(e2)
	require.True(t, ok)
	assert.InDelta(t, 102.0, gA.X, 0)
	assert.Equal(t, uint64(21), gB.ID)
	assert.Equal(t, uint16(77), gC.Counter)

	_, _, _, ok = abc.Get(e1)
	assert.False(t, ok)

	// World.Entities() matches all live entities.
	assert.Equal(t, 3, h.w.Entities().Count())
	assert.Equal(t, 1, h.w.Entities().Without(h.b).Count())

	// Query(a) exact matches only e3.
	onlyA, err := Query(h.a).Exact().Single()
	require.NoError(t, err)
	assert.Equal(t, e3, onlyA)
}

func TestEntity_ZeroAndCrossWorldHandlesPanic(t *testing.T) {
	t.Parallel()

	var zeroComp Component[testutils.ComponentA]

	require.Panics(t, func() { zeroComp.Has(1) })
	require.Panics(t, func() { zeroComp.Get(1) })
	require.Panics(t, func() { zeroComp.MustGet(1) })
	require.Panics(t, func() { zeroComp.Set(1, testutils.ComponentA{}) })
	require.Panics(t, func() { zeroComp.Remove(1) })
	require.Panics(t, func() {
		for range zeroComp.All() {
		}
	})
	require.Panics(t, func() { Query(zeroComp) })

	h1, h2 := newEntityTestWorld(t), newEntityTestWorld(t)
	require.Panics(t, func() { Query(h1.a, h2.b) })
	require.Panics(t, func() { Query2(h1.a, h2.b) })
	require.Panics(t, func() { Query2(h1.a, h1.b).With(h2.a) })
	require.Panics(t, func() { Query2(h1.a, h1.b).Without(h2.a) })
	require.Panics(t, func() { Query() })

	var zeroQuery EntityQuery

	require.Panics(t, func() { zeroQuery.Count() })

	var zeroPair PairQuery[testutils.ComponentA, testutils.ComponentB]

	require.Panics(t, func() { zeroPair.Count() })

	for _, id := range []EntityID{0, 999} {
		assert.False(t, h1.w.Alive(id))
		assert.False(t, h1.a.Has(id))
		assert.False(t, h1.w.Destroy(id))
		require.Panics(t, func() { h1.a.MustGet(id) })
		require.Panics(t, func() { h1.a.Set(id, testutils.ComponentA{}) })
		require.Panics(t, func() { h1.a.Remove(id) })
	}
}

// entityLink is a component without Name() (optional Name defaults to Go type name).
type entityLink struct {
	Target EntityID
}

// An ID stored in a component outlives its entity. Once a new entity reuses the index, the stored ID
// must resolve to "not found" rather than to the new entity, before and after a snapshot restore.
func TestEntity_StaleIDInComponentAfterReuse(t *testing.T) {
	t.Parallel()

	h := newEntityTestWorld(t)
	links := h.w.RegisterComponent[entityLink]()
	assert.Equal(t, "entityLink", links.Name())

	target := h.w.Create()
	h.a.Set(target, testutils.ComponentA{X: 1})

	holder := h.w.Create()
	links.Set(holder, entityLink{Target: target})

	require.True(t, h.w.Destroy(target))

	replacement := h.w.Create()
	h.a.Set(replacement, testutils.ComponentA{X: 2})

	assertStale := func(t *testing.T, w *World, compA Component[testutils.ComponentA], linkComp Component[entityLink]) {
		t.Helper()

		stale := linkComp.MustGet(holder).Target
		assert.False(t, w.Alive(stale))
		assert.False(t, compA.Has(stale))
		require.Panics(t, func() { compA.MustGet(stale) })
		require.Panics(t, func() { compA.Set(stale, testutils.ComponentA{X: 3}) })
		assert.False(t, w.Destroy(stale), "a stale ID must not destroy the replacement")
		assert.False(t, Query(compA).Has(stale))

		require.True(t, w.Alive(replacement))
		assert.Equal(t, testutils.ComponentA{X: 2}, *compA.MustGet(replacement))
	}

	assertStale(t, h.w, h.a, links)

	restored := newEntityTestWorld(t)
	restoredLinks := restored.w.RegisterComponent[entityLink]()

	var state cardinalv1.WorldState
	require.NoError(t, proto.Unmarshal(h.w.world.EncodeState(nil), &state))
	require.NoError(t, restored.w.world.FromProto(&state))

	assertStale(t, restored.w, restored.a, restoredLinks)
}

type plainCollectionsComp struct {
	Tags   []string
	Scores map[string]int
	Note   *string
}

func TestEntity_PlainGoCollectionsAndSnapshotRoundtrip(t *testing.T) {
	t.Parallel()

	w := &World{world: ecs.NewWorld()}
	comp := w.RegisterComponent[plainCollectionsComp]()

	note := "boss"
	eid := w.Create()
	c := comp.Set(eid, plainCollectionsComp{
		Tags:   []string{"fire"},
		Scores: map[string]int{"hp": 100},
		Note:   &note,
	})

	// Mutate plain slice and map directly in place without calling Set.
	c.Tags = append(c.Tags, "ice")
	c.Scores["mp"] = 50

	assert.Equal(t, []string{"fire", "ice"}, comp.MustGet(eid).Tags)
	assert.Equal(t, map[string]int{"hp": 100, "mp": 50}, comp.MustGet(eid).Scores)

	// Round-trip through snapshot.
	w2 := &World{world: ecs.NewWorld()}
	comp2 := w2.RegisterComponent[plainCollectionsComp]()

	var state cardinalv1.WorldState
	require.NoError(t, proto.Unmarshal(w.world.EncodeState(nil), &state))
	require.NoError(t, w2.world.FromProto(&state))

	got := comp2.MustGet(eid)
	assert.Equal(t, []string{"fire", "ice"}, got.Tags)
	assert.Equal(t, map[string]int{"hp": 100, "mp": 50}, got.Scores)
	require.NotNil(t, got.Note)
	assert.Equal(t, "boss", *got.Note)
}

func TestEntity_RegisterComponentIdempotentAndCollision(t *testing.T) {
	t.Parallel()

	w := &World{world: ecs.NewWorld()}

	require.Panics(t, func() { w.Component[testutils.ComponentA]() })

	a1 := w.RegisterComponent[testutils.ComponentA]()
	a2 := w.RegisterComponent[testutils.ComponentA]()
	a3 := w.Component[testutils.ComponentA]()

	eid := w.Create()
	a1.Set(eid, testutils.ComponentA{X: 42})
	assert.InDelta(t, 42.0, a2.MustGet(eid).X, 0)
	assert.InDelta(t, 42.0, a3.MustGet(eid).X, 0)

	// Pointer types and name collisions are rejected.
	require.Panics(t, func() { w.RegisterComponent[*testutils.ComponentA]() })
	require.Panics(t, func() { w.RegisterComponent[collidingComponent]() })
}

type collidingComponent struct{ testutils.ComponentA }
