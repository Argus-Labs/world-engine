package cardinal

import (
	"fmt"
	"testing"

	"github.com/argus-labs/world-engine/pkg/testutils"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestStore_PointerStabilityAcrossMutations verifies the core Design A1 guarantee: a *T obtained
// from Set or Get stays valid and pointing at the exact same component across slab growth (>64
// entities), destroying other entities, and adding/removing other components on the same entity.
func TestStore_PointerStabilityAcrossMutations(t *testing.T) {
	t.Parallel()

	w := newBareWorld()
	compA, err := w.tryRegisterComponent[testutils.ComponentA]()
	require.NoError(t, err)
	compB, err := w.tryRegisterComponent[testutils.ComponentB]()
	require.NoError(t, err)

	target := w.Create()
	ptr, err := compA.Set(target, testutils.ComponentA{X: 1, Y: 2, Z: 3})
	require.NoError(t, err)

	// Grow well past multiple [64]T slabs and [1024]uint32 sparse pages.
	others := make([]EntityID, 1200)
	for i := range others {
		others[i] = w.Create()
		_, err = compA.Set(others[i], testutils.ComponentA{X: float64(i)})
		require.NoError(t, err)
	}

	// Destroy half the other entities and attach/detach ComponentB on target itself.
	for i := 0; i < len(others); i += 2 {
		require.True(t, w.Destroy(others[i]))
	}

	_, err = compB.Set(target, testutils.ComponentB{ID: 77})
	require.NoError(t, err)
	require.NoError(t, compB.Remove(target))

	// Mutating through the original pointer still updates target in place.
	ptr.X = 42.5
	ptr.Z = -9.25

	got, ok := compA.Get(target)
	require.True(t, ok)
	assert.Same(t, ptr, got)
	assert.Equal(t, testutils.ComponentA{X: 42.5, Y: 2, Z: -9.25}, *got)
	require.NoError(t, w.state.checkWorld())
}

// TestStore_StalePointerWithinTickMissesOtherEntities checks that a slot freed during a tick is not
// reused before endTick in any build, so a write through a stale *T later in the same tick cannot
// land in another entity's component.
func TestStore_StalePointerWithinTickMissesOtherEntities(t *testing.T) {
	t.Parallel()

	free := map[string]func(w *World, c *componentStore[testutils.ComponentA], eid EntityID){
		"remove": func(_ *World, c *componentStore[testutils.ComponentA], eid EntityID) {
			require.NoError(t, c.Remove(eid))
		},
		"destroy": func(w *World, _ *componentStore[testutils.ComponentA], eid EntityID) {
			require.True(t, w.Destroy(eid))
		},
	}

	for name, freeSlot := range free {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			w := newBareWorld()
			c, err := w.tryRegisterComponent[testutils.ComponentA]()
			require.NoError(t, err)

			x, y := w.Create(), w.Create()
			_, err = c.Set(x, testutils.ComponentA{X: 1})
			require.NoError(t, err)

			w.state.beginTick()

			for eid, stale := range c.All() {
				require.Equal(t, x, eid)
				freeSlot(w, c, x)

				fresh, err := c.Set(y, testutils.ComponentA{X: 2})
				require.NoError(t, err)
				assert.NotSame(t, stale, fresh, "a slot freed this tick must not be reused before endTick")

				stale.X = 99

				got, ok := c.Get(y)
				require.True(t, ok)
				assert.InDelta(t, 2, got.X, 0, "a stale write must not reach another entity")
				require.NoError(t, w.state.checkWorld())

				*stale = testutils.ComponentA{} // undo, so the dev stale-write check passes at endTick
			}

			w.state.endTick()
			require.NoError(t, w.state.checkWorld())
		})
	}
}

// TestStore_TwoLevelBitsetAcrossLargeWorld exercises summary bitset words (>4,096 entities) and
// verifies sparse queries, Count, Single, Without, and Exact.
func TestStore_TwoLevelBitsetAcrossLargeWorld(t *testing.T) {
	t.Parallel()

	w := newBareWorld()
	compA, err := w.tryRegisterComponent[testutils.ComponentA]()
	require.NoError(t, err)
	compB, err := w.tryRegisterComponent[testutils.ComponentB]()
	require.NoError(t, err)
	compC, err := w.tryRegisterComponent[testutils.ComponentC]()
	require.NoError(t, err)

	const total = 9000 // Spans 3 summary words (3 * 4096 = 12,288)

	ids := make([]EntityID, total)

	var wantAB []EntityID

	for i := range total {
		e := w.Create()
		ids[i] = e

		if i%3 == 0 {
			_, err = compA.Set(e, testutils.ComponentA{X: float64(i)})
			require.NoError(t, err)
		}

		if i%500 == 0 {
			_, err = compB.Set(e, testutils.ComponentB{ID: uint64(i)})
			require.NoError(t, err)
		}

		if i == 7500 {
			_, err = compC.Set(e, testutils.ComponentC{Counter: 1})
			require.NoError(t, err)
		}

		if i%3 == 0 && i%500 == 0 {
			wantAB = append(wantAB, e)
		}
	}

	// Single on compC across 9,000 entities.
	cID, cPtr, err := compC.Single()
	require.NoError(t, err)
	assert.Equal(t, ids[7500], cID)
	assert.Equal(t, uint16(1), cPtr.Counter)

	// Multi-component query A + B.
	abSpec, err := newQuerySpec(w.state, []anyComponentStore{compA, compB}, nil, false)
	require.NoError(t, err)
	assert.Equal(t, len(wantAB), abSpec.Count())

	var gotAB []EntityID

	abSpec.Iter(func(eid EntityID, _ uint32) bool {
		gotAB = append(gotAB, eid)
		return true
	})
	assert.Equal(t, wantAB, gotAB)

	// Exclude C drops ids[7500].
	abNoC, err := newQuerySpec(w.state, []anyComponentStore{compA, compB}, []anyComponentStore{compC}, false)
	require.NoError(t, err)
	assert.Equal(t, len(wantAB)-1, abNoC.Count())

	// Exact A+B also drops ids[7500].
	abExact, err := newQuerySpec(w.state, []anyComponentStore{compA, compB}, nil, true)
	require.NoError(t, err)
	assert.Equal(t, len(wantAB)-1, abExact.Count())

	// Single on A+B+C finds ids[7500].
	abcSpec, err := newQuerySpec(w.state, []anyComponentStore{compA, compB, compC}, nil, true)
	require.NoError(t, err)
	singleID, _, err := abcSpec.Single()
	require.NoError(t, err)
	assert.Equal(t, ids[7500], singleID)

	require.NoError(t, w.state.checkWorld())
}

// TestWorld_MoreThan64Components exercises the extraMasks overflow path for component IDs >= 64
// across Set, Remove, Exact query, Destroy, and snapshot round-trip.
func TestWorld_MoreThan64Components(t *testing.T) {
	t.Parallel()

	type extraComp struct {
		Tag int
	}

	w := newBareWorld()
	stores := make([]*componentStore[extraComp], 70)

	for i := range stores {
		name := fmt.Sprintf("comp_%02d", i)
		s, err := registerComponentStore[extraComp](w.state, name)
		require.NoError(t, err)

		stores[i] = s
	}

	e := w.Create()
	_, err := stores[0].Set(e, extraComp{Tag: 10})
	require.NoError(t, err)
	_, err = stores[67].Set(e, extraComp{Tag: 67})
	require.NoError(t, err)

	exact0, err := newQuerySpec(w.state, []anyComponentStore{stores[0]}, nil, true)
	require.NoError(t, err)
	assert.Equal(t, 0, exact0.Count(), "exact {0} must not match entity that also has cid 67")

	exactBoth, err := newQuerySpec(w.state, []anyComponentStore{stores[0], stores[67]}, nil, true)
	require.NoError(t, err)
	assert.Equal(t, 1, exactBoth.Count())

	// Snapshot round-trip preserves cid >= 64.
	pb, err := w.state.toProto()
	require.NoError(t, err)

	w2 := newBareWorld()

	stores2 := make([]*componentStore[extraComp], 70)
	for i := range stores2 {
		s, err := registerComponentStore[extraComp](w2.state, fmt.Sprintf("comp_%02d", i))
		require.NoError(t, err)

		stores2[i] = s
	}

	require.NoError(t, w2.state.fromProto(pb))

	got67, ok := stores2[67].Get(e)
	require.True(t, ok)
	assert.Equal(t, 67, got67.Tag)

	// Existing handle stores2[67] saw the restored state; now remove and destroy.
	require.NoError(t, stores2[67].Remove(e))
	assert.False(t, stores2[67].Has(e))
	require.True(t, w2.Destroy(e))
	require.NoError(t, w.state.checkWorld())
	require.NoError(t, w2.state.checkWorld())
}
