package cardinal

import (
	"reflect"
	"testing"
	"time"

	"github.com/argus-labs/world-engine/pkg/immutable"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type aliasSliceComp struct{ Items []int }
type aliasMapComp struct{ Scores map[string]int }
type aliasPtrVal struct{ V int }
type aliasPtrComp struct{ Target *aliasPtrVal }
type aliasNestedSlice struct{ Inner []int }
type aliasNestedComp struct{ Buckets []aliasNestedSlice }
type aliasEmbeddedInner struct{ Items []int }
type aliasEmbeddedComp struct{ aliasEmbeddedInner }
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

	t.Run("shared slice through an unexported embedded struct", func(t *testing.T) {
		t.Parallel()

		w := newBareWorld()
		st, err := registerComponentStore[aliasEmbeddedComp](w.state, "embedded_comp")
		require.NoError(t, err)

		shared := []int{1, 2, 3}
		e1, e2 := w.Create(), w.Create()
		_, err = st.Set(e1, aliasEmbeddedComp{aliasEmbeddedInner{Items: shared}})
		require.NoError(t, err)
		_, err = st.Set(e2, aliasEmbeddedComp{aliasEmbeddedInner{Items: shared}})
		require.NoError(t, err)

		require.ErrorContains(t, w.state.checkNoAliases(), "shared slice")
	})

	t.Run("overlapping subslices", func(t *testing.T) {
		t.Parallel()

		w := newBareWorld()
		st, err := registerComponentStore[aliasSliceComp](w.state, "slice_comp")
		require.NoError(t, err)

		base := []int{1, 2, 3, 4}
		e1, e2 := w.Create(), w.Create()
		_, err = st.Set(e1, aliasSliceComp{Items: base[0:3]})
		require.NoError(t, err)
		_, err = st.Set(e2, aliasSliceComp{Items: base[1:4]})
		require.NoError(t, err)

		err = w.state.checkNoAliases()
		require.ErrorContains(t, err, "shared slice")
		require.ErrorContains(t, err, e1.String())
		require.ErrorContains(t, err, e2.String())
	})

	t.Run("subslice within another's spare capacity", func(t *testing.T) {
		t.Parallel()

		w := newBareWorld()
		st, err := registerComponentStore[aliasSliceComp](w.state, "slice_comp")
		require.NoError(t, err)

		// Appending to e1's slice writes into e2's elements, so they alias even without overlapping.
		base := []int{1, 2, 3, 4}
		e1, e2 := w.Create(), w.Create()
		_, err = st.Set(e1, aliasSliceComp{Items: base[:2]})
		require.NoError(t, err)
		_, err = st.Set(e2, aliasSliceComp{Items: base[2:]})
		require.NoError(t, err)

		require.ErrorContains(t, w.state.checkNoAliases(), "shared slice")
	})

	t.Run("disjoint subslices with capped capacity do not false-positive", func(t *testing.T) {
		t.Parallel()

		w := newBareWorld()
		st, err := registerComponentStore[aliasSliceComp](w.state, "slice_comp")
		require.NoError(t, err)

		base := []int{1, 2, 3, 4}
		e1, e2 := w.Create(), w.Create()
		_, err = st.Set(e1, aliasSliceComp{Items: base[0:2:2]})
		require.NoError(t, err)
		_, err = st.Set(e2, aliasSliceComp{Items: base[2:4]})
		require.NoError(t, err)

		require.NoError(t, w.state.checkNoAliases())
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

type cloneNested struct {
	aliasEmbeddedInner

	ByName  map[string][]int
	Ptrs    []*aliasPtrVal
	Arr     [2]map[int]int
	Deep    *aliasNestedComp
	Frozen  immutable.Slice[int]
	NilMap  map[string]int
	Skipped []int `msgpack:"-"`
}

func TestCloneRefsLeavesNoSharedMutableReference(t *testing.T) {
	t.Parallel()

	orig := cloneNested{
		Items:   []int{1},
		ByName:  map[string][]int{"a": {1, 2}},
		Ptrs:    []*aliasPtrVal{{V: 1}, nil},
		Arr:     [2]map[int]int{{1: 1}, nil},
		Deep:    &aliasNestedComp{Buckets: []aliasNestedSlice{{Inner: []int{3}}}},
		Frozen:  immutable.SliceOf(1, 2),
		Skipped: []int{4},
	}

	clone := orig
	cloneRefs(reflect.ValueOf(&clone).Elem())

	assert.Equal(t, orig, clone)
	assert.Nil(t, clone.NilMap)

	tr := newAliasTracker()
	require.NoError(t, tr.scanValue(reflect.ValueOf(orig), newEntityID(0, 1), "orig", ""))
	require.NoError(t, tr.scanValue(reflect.ValueOf(clone), newEntityID(1, 1), "clone", ""))
	require.NoError(t, tr.checkSlices())

	// A field the snapshot skips is not state, so it is left shared.
	assert.Equal(t, &orig.Skipped[0], &clone.Skipped[0])
}
