package cardinaltest

import (
	"reflect"
	"slices"
	"testing"

	"github.com/argus-labs/world-engine/pkg/cardinal"
	"github.com/argus-labs/world-engine/pkg/immutable"
	"github.com/argus-labs/world-engine/pkg/testutils"
	"github.com/stretchr/testify/require"
)

type fillProbeRow struct {
	Cells immutable.Slice[int32]
}

// fillProbe is the shape of a command payload that carries lists: ids, and rows that hold a Slice of
// their own, next to a plain field that must keep being filled as before.
type fillProbe struct {
	Ids   immutable.Slice[cardinal.EntityID]
	Rows  immutable.Slice[fillProbeRow]
	Plain int32
}

// TestFillRandom_FillsImmutableSlices pins that DST's random filler reaches into an immutable.Slice.
// The detection is a heuristic on package path, type name and field shape; if a refactor of
// immutable stopped it matching, every Slice would arrive empty and DST would pass regardless, so
// this is the only place that failure shows. It also pins that a payload the filler cannot address
// fails loudly instead of the same silence.
func TestFillRandom_FillsImmutableSlices(t *testing.T) {
	t.Parallel()
	prng := testutils.NewRand(t)
	live := []cardinal.EntityID{7, 8, 9}

	var sawIDs, sawNested, sawPlain bool

	for range 64 {
		var probe fillProbe
		fillRandom(prng, reflect.ValueOf(&probe).Elem(), live)

		sawIDs = sawIDs || probe.Ids.Len() > 0
		for _, row := range probe.Rows.All() {
			sawNested = sawNested || row.Cells.Len() > 0
		}

		sawPlain = sawPlain || probe.Plain != 0
	}

	require.True(t, sawIDs, "Slice[EntityID] was never filled")
	require.True(t, sawNested, "a Slice inside a Slice element was never filled")
	require.True(t, sawPlain, "plain fields must still be filled")

	// A non-addressable Slice cannot take values, and the struct walk would pass it by in silence.
	require.Panics(t, func() {
		fillRandom(prng, reflect.ValueOf(immutable.Slice[int32]{}), live)
	}, "an unaddressable Slice must fail loudly")
}

type fillMapProbe struct {
	Threat immutable.Map[cardinal.EntityID, int32]
	Nested immutable.Map[string, immutable.Map[uint8, fillProbeRow]]
}

// TestFillRandom_FillsImmutableMaps is the Map counterpart of TestFillRandom_FillsImmutableSlices.
func TestFillRandom_FillsImmutableMaps(t *testing.T) {
	t.Parallel()
	prng := testutils.NewRand(t)
	live := []cardinal.EntityID{7, 8, 9}

	var sawLiveKey, sawNested bool

	for range 64 {
		var probe fillMapProbe
		fillRandom(prng, reflect.ValueOf(&probe).Elem(), live)

		for k := range probe.Threat.Keys() {
			sawLiveKey = sawLiveKey || slices.Contains(live, k)
		}

		for inner := range probe.Nested.Values() {
			for row := range inner.Values() {
				sawNested = sawNested || row.Cells.Len() > 0
			}
		}
	}

	require.True(t, sawLiveKey, "Map[EntityID, _] never got a live entity as a key")
	require.True(t, sawNested, "a Slice inside a Map inside a Map was never filled")

	require.Panics(t, func() {
		fillRandom(prng, reflect.ValueOf(immutable.Map[string, int]{}), live)
	}, "an unaddressable Map must fail loudly")
}

type fillTree struct {
	Kids  immutable.Slice[fillTree]
	Index immutable.Map[string, fillTree]
	Plain []fillTree
}

func treeDepth(n fillTree) int {
	deepest := 0
	for kid := range n.Kids.Values() {
		deepest = max(deepest, treeDepth(kid))
	}

	for kid := range n.Index.Values() {
		deepest = max(deepest, treeDepth(kid))
	}

	for _, kid := range n.Plain {
		deepest = max(deepest, treeDepth(kid))
	}

	return 1 + deepest
}

// TestFillRandom_StopsOnRecursiveTypes pins that a type holding collections of itself is filled a
// few levels deep and then stops. Unbounded, each collection draws about two entries, so the tree
// keeps branching and the filler does not return.
func TestFillRandom_StopsOnRecursiveTypes(t *testing.T) {
	t.Parallel()
	prng := testutils.NewRand(t)

	deepest := 0

	for range 64 {
		var tree fillTree
		fillRandom(prng, reflect.ValueOf(&tree).Elem(), nil)
		deepest = max(deepest, treeDepth(tree))
	}

	require.Greater(t, deepest, 2, "a recursive type is filled more than one level deep")
	require.LessOrEqual(t, deepest, 1+maxFillRepeats+1, "and stops at the limit")
}
