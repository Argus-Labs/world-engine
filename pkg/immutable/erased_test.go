package immutable_test

import (
	"reflect"
	"slices"
	"strconv"
	"testing"
	"unsafe"

	"github.com/argus-labs/world-engine/pkg/immutable"
	"github.com/stretchr/testify/require"
)

// erasedElem is an element with padding, a string and a nested Slice, so a walker that got a stride
// or an offset wrong reads something other than what was stored.
type erasedElem struct {
	Flag  bool
	N     int64
	Name  string
	Items immutable.Slice[int32]
}

func makeElem(i int) erasedElem {
	return erasedElem{Flag: i%2 == 0, N: int64(i) * 7, Name: strconv.Itoa(i), Items: immutable.SliceOf(int32(i))}
}

func elemsEqual(a, b erasedElem) bool {
	return a.Flag == b.Flag && a.N == b.N && a.Name == b.Name && immutable.Equal(a.Items, b.Items)
}

// erasedLengths covers an empty Slice, a tail alone, exactly full leaves, and trees of one, two
// and three levels.
var erasedLengths = []int{0, 1, 31, 32, 33, 64, 65, 1023, 1024, 1025, 32*32 + 32, 32*32*32 + 5}

// walkSliceOf reads a Slice[T] back through WalkSlice.
func walkSliceOf[T any](t *testing.T, s *immutable.Slice[T]) []T {
	t.Helper()

	var out []T

	done := immutable.WalkSlice(unsafe.Pointer(s), func(run unsafe.Pointer, n int) bool {
		require.Positive(t, n, "a run is never empty")

		out = append(out, unsafe.Slice((*T)(run), n)...)

		return true
	})
	require.True(t, done)

	return out
}

func TestWalkSlice_VisitsEveryElementInOrder(t *testing.T) {
	t.Parallel()

	for _, n := range erasedLengths {
		words := make([]uint64, n)
		elems := make([]erasedElem, n)
		bytes := make([]byte, n)

		for i := range n {
			words[i], elems[i], bytes[i] = uint64(i)*0x9e3779b97f4a7c15, makeElem(i), byte(i)
		}

		ws, es, bs := immutable.SliceOf(words...), immutable.SliceOf(elems...), immutable.SliceOf(bytes...)

		require.Equal(t, n, immutable.SliceLenAt(unsafe.Pointer(&ws)))
		require.Equal(t, n, immutable.SliceLenAt(unsafe.Pointer(&es)))
		require.Equal(t, words, append([]uint64{}, walkSliceOf(t, &ws)...), "uint64, length %d", n)
		require.Equal(t, bytes, append([]byte{}, walkSliceOf(t, &bs)...), "byte, length %d", n)
		require.True(t, slices.EqualFunc(elems, walkSliceOf(t, &es), elemsEqual), "struct, length %d", n)

		// The same contents reached one Append at a time have the same runs.
		var grown immutable.Slice[uint64]
		for _, w := range words {
			grown.Append(w)
		}

		require.Equal(t, words, append([]uint64{}, walkSliceOf(t, &grown)...), "appended, length %d", n)
	}
}

func TestWalkSlice_ZeroSizeElements(t *testing.T) {
	t.Parallel()

	s := immutable.SliceOf(make([]struct{}, 100)...)
	total := 0

	require.True(t, immutable.WalkSlice(unsafe.Pointer(&s), func(_ unsafe.Pointer, n int) bool {
		total += n
		return true
	}))
	require.Equal(t, 100, total)
}

func TestWalkSlice_StopsWhenVisitSaysSo(t *testing.T) {
	t.Parallel()

	s := immutable.SliceOf(make([]int, 200)...)
	calls := 0

	require.False(t, immutable.WalkSlice(unsafe.Pointer(&s), func(unsafe.Pointer, int) bool {
		calls++
		return calls < 2
	}))
	require.Equal(t, 2, calls)
}

// pairRuns walks two Slices in step and returns how many runs were visited, how many elements they
// held, whether every visited pair was equal, and what the walk reported.
func pairRuns[T any](a, b *immutable.Slice[T], eq func(x, y T) bool) (int, int, bool, bool) {
	runs, elems, same := 0, 0, true
	done := immutable.WalkSlicePair(unsafe.Pointer(a), unsafe.Pointer(b), func(ra, rb unsafe.Pointer, n int) bool {
		runs++
		elems += n
		same = same && slices.EqualFunc(unsafe.Slice((*T)(ra), n), unsafe.Slice((*T)(rb), n), eq)

		return true
	})

	return runs, elems, same, done
}

func TestWalkSlicePair(t *testing.T) {
	t.Parallel()

	eq := func(x, y int) bool { return x == y }

	for _, n := range erasedLengths {
		items := make([]int, n)
		for i := range items {
			items[i] = i * 3
		}

		a := immutable.SliceOf(items...)

		// A copy shares everything: nothing is visited.
		shared := a
		runs, _, _, done := pairRuns(&a, &shared, eq)
		require.True(t, done)
		require.Zero(t, runs, "length %d: a copy shares all its storage", n)

		// The same contents built apart: every element is visited once and found equal.
		var apart immutable.Slice[int]
		for _, v := range items {
			apart.Append(v)
		}

		_, elems, same, done := pairRuns(&a, &apart, eq)
		require.True(t, done)
		require.True(t, same)
		require.Equal(t, n, elems, "length %d: storage built apart is all visited", n)

		if n == 0 {
			continue
		}

		// One element edited: only the run holding it is visited, and it differs.
		edited := a
		edited.Set(n/2, -1)

		runs, elems, same, done = pairRuns(&a, &edited, eq)
		require.True(t, done)
		require.False(t, same)
		require.Equal(t, 1, runs, "length %d: an edit copies one run", n)
		require.LessOrEqual(t, elems, 32)

		// A different length is unequal without a look.
		longer := a
		longer.Append(1)

		runs, _, _, done = pairRuns(&a, &longer, eq)
		require.False(t, done)
		require.Zero(t, runs)
	}
}

func TestWalkSlicePair_StopsWhenVisitSaysSo(t *testing.T) {
	t.Parallel()

	a := immutable.SliceOf(make([]int, 200)...)

	var b immutable.Slice[int]
	for range 200 {
		b.Append(0)
	}

	calls := 0

	require.False(t, immutable.WalkSlicePair(unsafe.Pointer(&a), unsafe.Pointer(&b),
		func(unsafe.Pointer, unsafe.Pointer, int) bool {
			calls++
			return false
		}))
	require.Equal(t, 1, calls)
}

// erasedEntry reads one entry of a Map[K, V] out of a run.
func erasedEntry[K immutable.Key, V any](run unsafe.Pointer, i int, size, valueOffset uintptr) (K, V) {
	at := unsafe.Add(run, uintptr(i)*size)
	return *(*K)(at), *(*V)(unsafe.Add(at, valueOffset))
}

type keyValue[K immutable.Key, V any] struct {
	k K
	v V
}

// walkMapOf reads a Map[K, V] back through WalkMap.
func walkMapOf[K immutable.Key, V any](t *testing.T, m *immutable.Map[K, V]) []keyValue[K, V] {
	t.Helper()

	size, valueOffset, ok := immutable.MapEntryLayout(reflect.TypeFor[immutable.Map[K, V]]())
	require.True(t, ok)

	var out []keyValue[K, V]

	done := immutable.WalkMap(unsafe.Pointer(m), func(run unsafe.Pointer, n int) bool {
		require.Positive(t, n, "a run is never empty")

		for i := range n {
			k, v := erasedEntry[K, V](run, i, size, valueOffset)
			out = append(out, keyValue[K, V]{k, v})
		}

		return true
	})
	require.True(t, done)

	return out
}

// erasedMapSizes covers an empty Map, one chunk, and index trees of one and more levels.
var erasedMapSizes = []int{0, 1, 16, 17, 129, 600, 5000}

func TestWalkMap_VisitsEveryEntryInKeyOrder(t *testing.T) {
	t.Parallel()

	for _, n := range erasedMapSizes {
		var (
			ints  immutable.Map[uint64, uint64]
			names immutable.Map[string, erasedElem]
			small immutable.Map[int8, bool]
		)

		for i := range n {
			ints.Set(uint64(i)*0x9e3779b97f4a7c15, uint64(i))
			names.Set("k"+strconv.Itoa(i), makeElem(i))
			small.Set(int8(i), i%3 == 0)
		}

		require.Equal(t, n, immutable.MapLenAt(unsafe.Pointer(&ints)))
		require.Equal(t, names.Len(), immutable.MapLenAt(unsafe.Pointer(&names)))
		require.Equal(t, small.Len(), immutable.MapLenAt(unsafe.Pointer(&small)))

		var wantInts []keyValue[uint64, uint64]
		for k, v := range ints.All() {
			wantInts = append(wantInts, keyValue[uint64, uint64]{k, v})
		}

		require.Equal(t, wantInts, walkMapOf(t, &ints), "uint64 keys, %d entries", n)

		var wantSmall []keyValue[int8, bool]
		for k, v := range small.All() {
			wantSmall = append(wantSmall, keyValue[int8, bool]{k, v})
		}

		require.Equal(t, wantSmall, walkMapOf(t, &small), "int8 keys, %d entries", n)

		got := walkMapOf(t, &names)
		i := 0

		for k, v := range names.All() {
			require.Equal(t, k, got[i].k)
			require.True(t, elemsEqual(v, got[i].v), "string keys, %d entries, key %s", n, k)

			i++
		}

		require.Len(t, got, i)
	}
}

func TestMapEntryLayout_RejectsOtherTypes(t *testing.T) {
	t.Parallel()

	for _, typ := range []reflect.Type{
		reflect.TypeFor[int](), reflect.TypeFor[map[int]int](), reflect.TypeFor[immutable.Slice[int]](),
		reflect.TypeFor[struct{ one []struct{ k, v int } }](),
	} {
		_, _, ok := immutable.MapEntryLayout(typ)
		require.False(t, ok, "%s", typ)
	}

	size, valueOffset, ok := immutable.MapEntryLayout(reflect.TypeFor[immutable.Map[uint8, uint64]]())
	require.True(t, ok)
	require.Equal(t, uintptr(16), size)
	require.Equal(t, uintptr(8), valueOffset, "the value is aligned after the key")
}

// pairMapRuns walks two Maps in step and returns how many runs were visited, how many entries they
// held, whether every visited pair was equal, and what the walk reported.
func pairMapRuns(a, b *immutable.Map[uint64, uint64]) (int, int, bool, bool) {
	size, valueOffset, _ := immutable.MapEntryLayout(reflect.TypeFor[immutable.Map[uint64, uint64]]())
	runs, entries, same := 0, 0, true
	done := immutable.WalkMapPair(unsafe.Pointer(a), unsafe.Pointer(b), func(ra, rb unsafe.Pointer, n int) bool {
		runs++
		entries += n

		for i := range n {
			ka, va := erasedEntry[uint64, uint64](ra, i, size, valueOffset)
			kb, vb := erasedEntry[uint64, uint64](rb, i, size, valueOffset)
			same = same && ka == kb && va == vb
		}

		return true
	})

	return runs, entries, same, done
}

func TestWalkMapPair(t *testing.T) {
	t.Parallel()

	for _, n := range erasedMapSizes {
		var a, reversed immutable.Map[uint64, uint64]

		for i := range n {
			a.Set(uint64(i)*0x9e3779b97f4a7c15, uint64(i))

			j := n - 1 - i
			reversed.Set(uint64(j)*0x9e3779b97f4a7c15, uint64(j))
		}

		// A copy shares everything: nothing is visited.
		shared := a
		runs, _, _, done := pairMapRuns(&a, &shared)
		require.True(t, done)
		require.Zero(t, runs, "%d entries: a copy shares all its storage", n)

		// The same entries inserted in the opposite order are laid out alike and found equal.
		_, entries, same, done := pairMapRuns(&a, &reversed)
		require.True(t, done, "%d entries: equal Maps are laid out alike", n)
		require.True(t, same)
		require.Equal(t, n, entries)

		if n == 0 {
			continue
		}

		// One value edited: the walk finishes and the visited runs show the difference.
		edited := a
		edited.Set(0, 99)

		runs, _, same, done = pairMapRuns(&a, &edited)
		require.True(t, done)
		require.False(t, same)
		require.Equal(t, 1, runs, "%d entries: an edit copies one run", n)

		// A different size is unequal without a look.
		bigger := a
		bigger.Set(1, 1)

		runs, _, _, done = pairMapRuns(&a, &bigger)
		require.False(t, done)
		require.Zero(t, runs)

		// The same size with one key swapped for another: either the layout differs, or a visited
		// run shows the difference.
		swapped := a
		swapped.Delete(0)
		swapped.Set(3, 3)

		_, _, same, done = pairMapRuns(&a, &swapped)
		require.False(t, done && same, "%d entries: Maps with different keys compare equal", n)
	}
}

// TestWalk_DoesNotAllocate: the walkers are for paths that must not allocate. A closure passed to
// them that captures local variables stays on the stack.
func TestWalk_DoesNotAllocate(t *testing.T) {
	if raceEnabled {
		t.Skip("the race detector changes escape analysis")
	}

	list := immutable.SliceOf(make([]uint64, 5000)...)

	var relist immutable.Slice[uint64]
	for range 5000 {
		relist.Append(0)
	}

	var dict, redict immutable.Map[uint64, uint64]
	for i := range uint64(600) {
		dict.Set(i, i)
		redict.Set(599-i, 599-i)
	}

	var sink int

	require.Zero(t, testing.AllocsPerRun(50, func() {
		total, pairs := 0, 0

		immutable.WalkSlice(unsafe.Pointer(&list), func(_ unsafe.Pointer, n int) bool {
			total += n
			return true
		})
		immutable.WalkSlicePair(unsafe.Pointer(&list), unsafe.Pointer(&relist),
			func(_, _ unsafe.Pointer, n int) bool {
				pairs += n
				return true
			})
		immutable.WalkMap(unsafe.Pointer(&dict), func(_ unsafe.Pointer, n int) bool {
			total += n
			return true
		})
		immutable.WalkMapPair(unsafe.Pointer(&dict), unsafe.Pointer(&redict),
			func(_, _ unsafe.Pointer, n int) bool {
				pairs += n
				return true
			})

		sink += total + pairs + immutable.SliceLenAt(unsafe.Pointer(&list)) + immutable.MapLenAt(unsafe.Pointer(&dict))
	}))
	require.Positive(t, sink)
}
