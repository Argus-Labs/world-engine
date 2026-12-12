package immutable

import (
	"reflect"
	"unsafe"
)

// The functions in this file read a Slice or a Map through an untyped pointer, for a caller that
// knows the element types only through reflection and must not allocate: one that compares or
// hashes whole component values, such as a state digest. Everything else should use the typed
// methods.
//
// They work because the parts of a Slice and a Map that lead to the elements are laid out the same
// whatever the element types are: a Slice's header and its tree nodes are pointers, slice headers
// and integers, and so are a Map's header and its index nodes. The walkers read those parts through
// one fixed instantiation (erasedSlice, erasedMap) and never touch an element: they hand the caller
// a pointer to the first element of each run and the number of elements in it. The caller supplies
// the stride, which is the element type's size for a Slice and MapEntryLayout's size for a Map.
//
// A run is storage a Slice or Map shares with its copies, and is never written: the caller must
// only read it. The pointers are valid for as long as the value they were read from is reachable.

type (
	// erasedSlice is the instantiation every Slice is read through. A []byte here is some []T: its
	// data pointer and its length, counted in elements, are T's; nothing indexes it.
	erasedSlice = Slice[byte]
	erasedNode  = vnode[byte]

	// erasedMap is the instantiation every Map is read through, on the same terms.
	erasedMap     = Map[uint8, struct{}]
	erasedMapNode = mnode[uint8, struct{}]
	erasedEntries = []entry[uint8, struct{}]
)

// SliceLenAt returns the length of the Slice that s points at.
func SliceLenAt(s unsafe.Pointer) int {
	return (*erasedSlice)(s).n
}

// WalkSlice calls visit for each run of consecutive elements of the Slice that s points at, in
// order: run points at the run's first element and n is how many elements it holds. Runs are
// never empty, and where one ends depends only on the Slice's length. It stops when visit returns
// false, and reports whether every call returned true.
func WalkSlice(s unsafe.Pointer, visit func(run unsafe.Pointer, n int) bool) bool {
	v := (*erasedSlice)(s)
	if v.root != nil && !walkSliceNode(v.root, v.shift, visit) {
		return false
	}

	if len(v.tail) > 0 {
		return visit(unsafe.Pointer(unsafe.SliceData(v.tail)), len(v.tail))
	}

	return true
}

func walkSliceNode(node *erasedNode, shift uint, visit func(run unsafe.Pointer, n int) bool) bool {
	if shift == 0 {
		return visit(unsafe.Pointer(unsafe.SliceData(node.items)), len(node.items))
	}

	for _, kid := range node.kids {
		if !walkSliceNode(kid, shift-chunkBits, visit) {
			return false
		}
	}

	return true
}

// WalkSlicePair walks the two Slices that a and b point at, which must have the same element type,
// in step. It calls visit for each pair of runs at the same position that do not share storage;
// runs they share are equal without a look, as in EqualFunc, and are skipped. It reports whether
// the Slices have the same length and every call returned true. When the lengths differ it calls
// visit not at all.
func WalkSlicePair(a, b unsafe.Pointer, visit func(runA, runB unsafe.Pointer, n int) bool) bool {
	x, y := (*erasedSlice)(a), (*erasedSlice)(b)
	if x.n != y.n {
		return false
	}
	// Equal lengths give the same shape, so the two trees line up node for node.
	if x.root != nil && !walkSliceNodePair(x.root, y.root, x.shift, visit) {
		return false
	}

	return visitRunPair(
		unsafe.Pointer(unsafe.SliceData(x.tail)), unsafe.Pointer(unsafe.SliceData(y.tail)), len(x.tail), visit)
}

func walkSliceNodePair(
	a, b *erasedNode, shift uint, visit func(runA, runB unsafe.Pointer, n int) bool,
) bool {
	if a == b {
		return true
	}

	if shift == 0 {
		return visitRunPair(
			unsafe.Pointer(unsafe.SliceData(a.items)), unsafe.Pointer(unsafe.SliceData(b.items)), len(a.items), visit)
	}

	for i, kid := range a.kids {
		if !walkSliceNodePair(kid, b.kids[i], shift-chunkBits, visit) {
			return false
		}
	}

	return true
}

// visitRunPair visits two runs of n elements each, unless they are empty or the same storage. Two
// runs of a zero-size type may share an address without sharing storage, but then every element
// equals every other.
func visitRunPair(a, b unsafe.Pointer, n int, visit func(runA, runB unsafe.Pointer, n int) bool) bool {
	if n == 0 || a == b {
		return true
	}

	return visit(a, b, n)
}

// MapLenAt returns the number of entries in the Map that m points at.
func MapLenAt(m unsafe.Pointer) int {
	return (*erasedMap)(m).n
}

// MapEntryLayout reports how a Map of type t stores one entry: the key is at offset 0, the value at
// valueOffset, and entries follow one another every size bytes. It reports false when t is not an
// instantiation of Map.
//
//nolint:nonamedreturns // The names are the documentation: they say which uintptr is which.
func MapEntryLayout(t reflect.Type) (size, valueOffset uintptr, ok bool) {
	if _, _, isMap := MapTypes(t); !isMap {
		return 0, 0, false
	}

	one, _ := t.FieldByName("one")
	e := one.Type.Elem()

	return e.Size(), e.Field(1).Offset, true
}

// WalkMap calls visit for each run of consecutive entries of the Map that m points at, in key
// order: run points at the run's first entry, laid out as MapEntryLayout says, and n is how many
// entries it holds. Runs are never empty. Where one ends is the same for equal Maps in one process
// and differs between processes, so a caller that hashes must hash entry by entry. It stops when
// visit returns false, and reports whether every call returned true.
func WalkMap(m unsafe.Pointer, visit func(run unsafe.Pointer, n int) bool) bool {
	v := (*erasedMap)(m)

	switch {
	case v.one != nil:
		return visit(unsafe.Pointer(unsafe.SliceData(v.one)), len(v.one))
	case v.root != nil:
		return walkMapNode(v.root, visit)
	}

	return true
}

func walkMapNode(node *erasedMapNode, visit func(run unsafe.Pointer, n int) bool) bool {
	if node.kids == nil {
		for _, c := range node.chunks {
			if !visit(unsafe.Pointer(unsafe.SliceData(c)), len(c)) {
				return false
			}
		}

		return true
	}

	for _, kid := range node.kids {
		if !walkMapNode(kid, visit) {
			return false
		}
	}

	return true
}

// WalkMapPair walks the two Maps that a and b point at, which must have the same key and value
// types, in step. It calls visit for each pair of runs at the same position that do not share
// storage; runs they share are skipped, as in EqualFunc. Equal key sets are laid out alike, so two
// Maps laid out differently hold different keys: it then returns false, having called visit for
// the runs before the difference. It reports whether the Maps have the same layout and every call
// returned true. visit must compare the keys as well as the values.
func WalkMapPair(a, b unsafe.Pointer, visit func(runA, runB unsafe.Pointer, n int) bool) bool {
	x, y := (*erasedMap)(a), (*erasedMap)(b)
	if x.n != y.n || (x.root == nil) != (y.root == nil) {
		return false
	}

	if x.root == nil {
		return visitEntriesPair(x.one, y.one, visit)
	}

	return walkMapNodePair(x.root, y.root, visit)
}

func walkMapNodePair(a, b *erasedMapNode, visit func(runA, runB unsafe.Pointer, n int) bool) bool {
	if a == b {
		return true
	}

	if len(a.keys) != len(b.keys) || (a.kids == nil) != (b.kids == nil) {
		return false
	}

	if a.kids == nil {
		for i, c := range a.chunks {
			if !visitEntriesPair(c, b.chunks[i], visit) {
				return false
			}
		}

		return true
	}

	for i, kid := range a.kids {
		if !walkMapNodePair(kid, b.kids[i], visit) {
			return false
		}
	}

	return true
}

func visitEntriesPair(a, b erasedEntries, visit func(runA, runB unsafe.Pointer, n int) bool) bool {
	if len(a) != len(b) {
		return false
	}

	return visitRunPair(unsafe.Pointer(unsafe.SliceData(a)), unsafe.Pointer(unsafe.SliceData(b)), len(a), visit)
}
