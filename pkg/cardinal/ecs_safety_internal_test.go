package cardinal

import (
	"reflect"
	"testing"
	"time"

	"github.com/argus-labs/world-engine/pkg/immutable"
	"github.com/stretchr/testify/require"
)

type aliasSliceComp struct{ Items []int }
type aliasMapComp struct{ Scores map[string]int }
type aliasPtrVal struct{ V int }
type aliasPtrComp struct{ Target *aliasPtrVal }
type aliasNestedSlice struct{ Inner []int }
type aliasNestedComp struct{ Buckets []aliasNestedSlice }
type aliasImmutableComp struct {
	Items immutable.Slice[int]
	Bag   immutable.Map[string, int]
	At    time.Time
}

func TestSafety_AliasDetectorCatchesSharedMutableRefs(t *testing.T) {
	t.Parallel()

	t.Run("shared slice", func(t *testing.T) {
		t.Parallel()

		w := newBareWorld()
		w.state.checkAliases = true
		st, err := registerComponentStore[aliasSliceComp](w.state, "slice_comp")
		require.NoError(t, err)

		shared := []int{1, 2, 3}
		e1, e2 := w.Create(), w.Create()
		_, err = st.Set(e1, aliasSliceComp{Items: shared})
		require.NoError(t, err)
		_, err = st.Set(e2, aliasSliceComp{Items: shared})
		require.NoError(t, err)

		err = w.state.checkNoAliases()
		require.ErrorContains(t, err, "shared slice")
		require.ErrorContains(t, err, e1.String())
		require.ErrorContains(t, err, e2.String())
		require.Panics(t, func() { _, _ = w.state.toProto() })
	})

	t.Run("shared nested slice", func(t *testing.T) {
		t.Parallel()

		w := newBareWorld()
		st, err := registerComponentStore[aliasNestedComp](w.state, "nested_comp")
		require.NoError(t, err)

		shared := []int{7, 8}
		e1, e2 := w.Create(), w.Create()
		_, err = st.Set(e1, aliasNestedComp{Buckets: []aliasNestedSlice{{Inner: shared}}})
		require.NoError(t, err)
		_, err = st.Set(e2, aliasNestedComp{Buckets: []aliasNestedSlice{{Inner: shared}}})
		require.NoError(t, err)

		require.ErrorContains(t, w.state.checkNoAliases(), "shared slice")
	})

	t.Run("shared map", func(t *testing.T) {
		t.Parallel()

		w := newBareWorld()
		st, err := registerComponentStore[aliasMapComp](w.state, "map_comp")
		require.NoError(t, err)

		shared := map[string]int{"gold": 10}
		e1, e2 := w.Create(), w.Create()
		_, err = st.Set(e1, aliasMapComp{Scores: shared})
		require.NoError(t, err)
		_, err = st.Set(e2, aliasMapComp{Scores: shared})
		require.NoError(t, err)

		require.ErrorContains(t, w.state.checkNoAliases(), "shared map")
	})

	t.Run("shared pointer", func(t *testing.T) {
		t.Parallel()

		w := newBareWorld()
		st, err := registerComponentStore[aliasPtrComp](w.state, "ptr_comp")
		require.NoError(t, err)

		shared := &aliasPtrVal{V: 5}
		e1, e2 := w.Create(), w.Create()
		_, err = st.Set(e1, aliasPtrComp{Target: shared})
		require.NoError(t, err)
		_, err = st.Set(e2, aliasPtrComp{Target: shared})
		require.NoError(t, err)

		require.ErrorContains(t, w.state.checkNoAliases(), "shared pointer")
	})

	t.Run("immutable collections and time.Time do not false-positive", func(t *testing.T) {
		t.Parallel()

		w := newBareWorld()
		w.state.checkAliases = true
		st, err := registerComponentStore[aliasImmutableComp](w.state, "imm_comp")
		require.NoError(t, err)

		sharedSlice := immutable.SliceOf(1, 2, 3)

		var sharedMap immutable.Map[string, int]

		sharedMap.Set("a", 1)

		now := time.Date(2026, time.January, 1, 0, 0, 0, 0, time.UTC)

		e1, e2 := w.Create(), w.Create()
		_, err = st.Set(e1, aliasImmutableComp{Items: sharedSlice, Bag: sharedMap, At: now})
		require.NoError(t, err)
		_, err = st.Set(e2, aliasImmutableComp{Items: sharedSlice, Bag: sharedMap, At: now})
		require.NoError(t, err)

		require.NoError(t, w.state.checkNoAliases())
		_, err = w.state.toProto()
		require.NoError(t, err)
	})
}

type cyclicPtrNode struct {
	V    int
	Next *cyclicPtrNode
}

type cyclicMutualA struct{ B *cyclicMutualB }
type cyclicMutualB struct{ A *cyclicMutualA }

type cyclicPlainMap struct {
	Kids map[string]cyclicPlainMap
}

type cyclicPlainSlice struct {
	Children []cyclicPlainSlice
}

type nonCyclicDAG struct {
	Left  *aliasPtrVal
	Right *aliasPtrVal
}

func TestSafety_ValidateTypeRejectsMutableCyclesAllowsDAGAndImmutableTrees(t *testing.T) {
	t.Parallel()

	require.ErrorContains(t, validateType(reflect.TypeFor[cyclicPtrNode]()), "recursive type cycle")
	require.ErrorContains(t, validateType(reflect.TypeFor[cyclicMutualA]()), "recursive type cycle")
	require.ErrorContains(t, validateType(reflect.TypeFor[cyclicPlainMap]()), "recursive type cycle")
	require.ErrorContains(t, validateType(reflect.TypeFor[cyclicPlainSlice]()), "recursive type cycle")
	require.NoError(t, validateType(reflect.TypeFor[nonCyclicDAG]()))
	require.NoError(t, validateType(reflect.TypeFor[selfViaImmutable]()))
	require.NoError(t, validateType(reflect.TypeFor[selfViaMap]()))
}
