package cardinal

import (
	"fmt"
	"reflect"
	"slices"
	"sync"
	"unsafe"

	"github.com/argus-labs/world-engine/pkg/immutable"
)

// The core compares and hashes List and Map fields inside values whose type it knows only through
// reflection, on a path that must not allocate. pkg/immutable has no exported way to walk a
// collection without knowing its element type at compile time, so the walkers below read its
// storage directly. They take every offset from reflection at registration and check each field's
// shape first (listLayoutOf, mapLayoutOf): if pkg/immutable changes its layout, registration fails
// with an error instead of the walkers reading the wrong memory.
//
// The shape check cannot see a change that keeps the fields and moves the elements, such as a
// different leaf size. checkImmutableLayout covers that: once per process, before the first shard
// is built, it walks a List and a Map of known contents and compares what the walkers read with
// what the collections' own iterators yield.
//
// Storage reached from a List or Map is never written once a value holds it, so the walkers only
// read.

const (
	ptrSize        = unsafe.Sizeof(unsafe.Pointer(nil))
	sliceSize      = unsafe.Sizeof(sliceHeader{})
	listChunkBits  = 5 // pkg/immutable's chunkBits: a leaf holds 1<<5 elements
	immutablePanic = "pkg/immutable layout changed"
)

// sliceHeader is the memory layout of a Go slice.
type sliceHeader struct {
	data unsafe.Pointer
	len  int
	_    int // cap
}

func sliceAt(p unsafe.Pointer, off uintptr) *sliceHeader {
	return (*sliceHeader)(unsafe.Add(p, off))
}

func pointerAt(p unsafe.Pointer, off uintptr) unsafe.Pointer {
	return *(*unsafe.Pointer)(unsafe.Add(p, off))
}

func intAt(p unsafe.Pointer, off uintptr) int {
	return *(*int)(unsafe.Add(p, off))
}

// listLayout holds the field offsets of immutable.Slice[E] and its tree node.
type listLayout struct {
	root, tail, n, shift uintptr // Slice[E]
	kids, items          uintptr // vnode[E]
}

// listLayoutOf reads the layout of the List type t, whose element type is elem.
func listLayoutOf(t, elem reflect.Type) (*listLayout, error) {
	root, okRoot := t.FieldByName("root")
	tail, okTail := t.FieldByName("tail")
	n, okN := t.FieldByName("n")
	shift, okShift := t.FieldByName("shift")

	if !okRoot || !okTail || !okN || !okShift || t.NumField() != 4 ||
		root.Type.Kind() != reflect.Pointer || root.Type.Elem().Kind() != reflect.Struct ||
		tail.Type != reflect.SliceOf(elem) || n.Type.Kind() != reflect.Int || shift.Type.Kind() != reflect.Uint {
		return nil, layoutError(t)
	}

	node := root.Type.Elem()
	kids, okKids := node.FieldByName("kids")
	items, okItems := node.FieldByName("items")

	if !okKids || !okItems || node.NumField() != 2 ||
		kids.Type != reflect.SliceOf(root.Type) || items.Type != reflect.SliceOf(elem) {
		return nil, layoutError(t)
	}

	return &listLayout{
		root: root.Offset, tail: tail.Offset, n: n.Offset, shift: shift.Offset,
		kids: kids.Offset, items: items.Offset,
	}, nil
}

func layoutError(t reflect.Type) error {
	return fmt.Errorf("%w: %s: %s", ErrInvalidType, t.String(), immutablePanic)
}

//nolint:gochecknoglobals // pkg/immutable's layout cannot change while the program runs: check once
var immutableLayoutChecked = sync.OnceValue(checkImmutableLayout)

// checkImmutableLayout reports an error when the walkers do not read a List or a Map the way
// pkg/immutable's own iterators do.
func checkImmutableLayout() error {
	// Long enough for a List three levels deep and a Map of several chunks.
	const listLen, mapLen = 1100, 600

	var (
		list, relist immutable.Slice[uint64]
		dict, redict immutable.Map[uint64, uint64]
	)

	for i := range uint64(listLen) {
		list.Append(i * hashK2)
	}

	for i := range uint64(mapLen) {
		dict.Set(i*hashK3, i)
		redict.Set((mapLen-1-i)*hashK3, mapLen-1-i)
	}

	// The same contents reached by another route.
	relist.Append(1)
	relist.Append(slices.Collect(list.Values())...)
	relist.Delete(0, 1)

	wantList, wantMap := mix(hashK0, listLen), mix(hashK0, mapLen)
	for v := range list.Values() {
		wantList = mix(wantList, v)
	}

	for k, v := range dict.All() {
		wantMap = mix(mix(wantMap, k), v)
	}

	b := newPlanBuilder()
	listType := reflect.TypeFor[immutable.Slice[uint64]]()
	mapType := reflect.TypeFor[immutable.Map[uint64, uint64]]()

	listPlan, err := b.plan(listType)
	if err != nil {
		return err
	}

	mapPlan, err := b.plan(mapType)
	if err != nil {
		return err
	}

	if listPlan.hash(hashK0, unsafe.Pointer(&list)) != wantList ||
		!listPlan.equal(unsafe.Pointer(&list), unsafe.Pointer(&relist)) {
		return layoutError(listType)
	}

	if mapPlan.hash(hashK0, unsafe.Pointer(&dict)) != wantMap ||
		!mapPlan.equal(unsafe.Pointer(&dict), unsafe.Pointer(&redict)) {
		return layoutError(mapType)
	}

	return nil
}

// equal compares two Lists element by element. Storage both share is equal without a look.
func (l *listLayout) equal(a, b unsafe.Pointer, elem *typePlan) bool {
	n := intAt(a, l.n)
	if n != intAt(b, l.n) {
		return false
	}

	if n == 0 {
		return true
	}

	// Equal lengths give the same tree shape, so the two trees line up node for node.
	rootA, rootB := pointerAt(a, l.root), pointerAt(b, l.root)
	if rootA != rootB {
		shift := *(*uint)(unsafe.Add(a, l.shift))
		if rootA == nil || rootB == nil || !l.equalNodes(rootA, rootB, shift, elem) {
			return false
		}
	}

	tailA, tailB := sliceAt(a, l.tail), sliceAt(b, l.tail)

	return tailA.len == tailB.len && equalItems(tailA.data, tailB.data, tailA.len, elem)
}

func (l *listLayout) equalNodes(a, b unsafe.Pointer, shift uint, elem *typePlan) bool {
	if a == b {
		return true
	}

	if shift == 0 {
		itemsA, itemsB := sliceAt(a, l.items), sliceAt(b, l.items)
		return itemsA.len == itemsB.len && equalItems(itemsA.data, itemsB.data, itemsA.len, elem)
	}

	kidsA, kidsB := sliceAt(a, l.kids), sliceAt(b, l.kids)
	if kidsA.len != kidsB.len {
		return false
	}

	for i := range kidsA.len {
		at := uintptr(i) * ptrSize
		if !l.equalNodes(pointerAt(kidsA.data, at), pointerAt(kidsB.data, at), shift-listChunkBits, elem) {
			return false
		}
	}

	return true
}

// hash absorbs a List's length and its elements in order.
func (l *listLayout) hash(h uint64, v unsafe.Pointer, elem *typePlan) uint64 {
	n := intAt(v, l.n)
	h = mix(h, uint64(n)) //nolint:gosec // G115: a length is non-negative.

	if n == 0 {
		return h
	}

	if root := pointerAt(v, l.root); root != nil {
		h = l.hashNode(h, root, *(*uint)(unsafe.Add(v, l.shift)), elem)
	}

	tail := sliceAt(v, l.tail)

	return hashItems(h, tail.data, tail.len, elem)
}

func (l *listLayout) hashNode(h uint64, node unsafe.Pointer, shift uint, elem *typePlan) uint64 {
	if shift == 0 {
		items := sliceAt(node, l.items)
		return hashItems(h, items.data, items.len, elem)
	}

	kids := sliceAt(node, l.kids)
	for i := range kids.len {
		h = l.hashNode(h, pointerAt(kids.data, uintptr(i)*ptrSize), shift-listChunkBits, elem)
	}

	return h
}

// mapLayout holds the field offsets of immutable.Map[K, V], its entry and its index node.
type mapLayout struct {
	one, root, n uintptr // Map[K, V]
	entry        uintptr // size of entry[K, V]
	key, value   uintptr // entry[K, V]
	kids, chunks uintptr // mnode[K, V]
}

// mapLayoutOf reads the layout of the Map type t with the given key and value types.
func mapLayoutOf(t, key, value reflect.Type) (*mapLayout, error) {
	one, okOne := t.FieldByName("one")
	root, okRoot := t.FieldByName("root")
	n, okN := t.FieldByName("n")

	if !okOne || !okRoot || !okN || t.NumField() != 3 ||
		one.Type.Kind() != reflect.Slice || one.Type.Elem().Kind() != reflect.Struct ||
		root.Type.Kind() != reflect.Pointer || root.Type.Elem().Kind() != reflect.Struct ||
		n.Type.Kind() != reflect.Int {
		return nil, layoutError(t)
	}

	entry := one.Type.Elem()
	if entry.NumField() != 2 || entry.Field(0).Type != key || entry.Field(1).Type != value {
		return nil, layoutError(t)
	}

	node := root.Type.Elem()
	keys, okKeys := node.FieldByName("keys")
	kids, okKids := node.FieldByName("kids")
	chunks, okChunks := node.FieldByName("chunks")

	if !okKeys || !okKids || !okChunks || node.NumField() != 3 || keys.Type != reflect.SliceOf(key) ||
		kids.Type != reflect.SliceOf(root.Type) || chunks.Type != reflect.SliceOf(one.Type) {
		return nil, layoutError(t)
	}

	return &mapLayout{
		one: one.Offset, root: root.Offset, n: n.Offset,
		entry: entry.Size(), key: entry.Field(0).Offset, value: entry.Field(1).Offset,
		kids: kids.Offset, chunks: chunks.Offset,
	}, nil
}

// equal compares two Maps entry by entry. Where a Map cuts its entries into chunks depends only on
// its keys (and a per-process seed), so two Maps with the same keys are laid out alike, and a
// difference in layout is a difference in keys.
func (m *mapLayout) equal(a, b unsafe.Pointer, key, value *typePlan) bool {
	n := intAt(a, m.n)
	if n != intAt(b, m.n) {
		return false
	}

	if n == 0 {
		return true
	}

	oneA, oneB := sliceAt(a, m.one), sliceAt(b, m.one)
	if (oneA.data == nil) != (oneB.data == nil) {
		return false
	}

	if oneA.data != nil {
		return m.equalChunks(oneA, oneB, key, value)
	}

	rootA, rootB := pointerAt(a, m.root), pointerAt(b, m.root)

	return rootA != nil && rootB != nil && m.equalNodes(rootA, rootB, key, value)
}

func (m *mapLayout) equalNodes(a, b unsafe.Pointer, key, value *typePlan) bool {
	if a == b {
		return true
	}

	kidsA, kidsB := sliceAt(a, m.kids), sliceAt(b, m.kids)
	if kidsA.len != kidsB.len || (kidsA.data == nil) != (kidsB.data == nil) {
		return false
	}

	if kidsA.data != nil {
		for i := range kidsA.len {
			at := uintptr(i) * ptrSize
			if !m.equalNodes(pointerAt(kidsA.data, at), pointerAt(kidsB.data, at), key, value) {
				return false
			}
		}

		return true
	}

	chunksA, chunksB := sliceAt(a, m.chunks), sliceAt(b, m.chunks)
	if chunksA.len != chunksB.len {
		return false
	}

	for i := range chunksA.len {
		at := uintptr(i) * sliceSize
		if !m.equalChunks(sliceAt(chunksA.data, at), sliceAt(chunksB.data, at), key, value) {
			return false
		}
	}

	return true
}

func (m *mapLayout) equalChunks(a, b *sliceHeader, key, value *typePlan) bool {
	if a.len != b.len {
		return false
	}

	if a.data == b.data {
		return true
	}

	for i := range a.len {
		at := uintptr(i) * m.entry
		entryA, entryB := unsafe.Add(a.data, at), unsafe.Add(b.data, at)

		if !key.equal(unsafe.Add(entryA, m.key), unsafe.Add(entryB, m.key)) ||
			!value.equal(unsafe.Add(entryA, m.value), unsafe.Add(entryB, m.value)) {
			return false
		}
	}

	return true
}

// hash absorbs a Map's size and its entries in key order. It absorbs entries one by one and
// nothing about the chunks that hold them: chunk boundaries follow a seed drawn per process, and
// the digest must be the same in every process.
func (m *mapLayout) hash(h uint64, v unsafe.Pointer, key, value *typePlan) uint64 {
	n := intAt(v, m.n)
	h = mix(h, uint64(n)) //nolint:gosec // G115: a size is non-negative.

	if n == 0 {
		return h
	}

	if one := sliceAt(v, m.one); one.data != nil {
		return m.hashChunk(h, one, key, value)
	}

	if root := pointerAt(v, m.root); root != nil {
		h = m.hashNode(h, root, key, value)
	}

	return h
}

func (m *mapLayout) hashNode(h uint64, node unsafe.Pointer, key, value *typePlan) uint64 {
	if kids := sliceAt(node, m.kids); kids.data != nil {
		for i := range kids.len {
			h = m.hashNode(h, pointerAt(kids.data, uintptr(i)*ptrSize), key, value)
		}

		return h
	}

	chunks := sliceAt(node, m.chunks)
	for i := range chunks.len {
		h = m.hashChunk(h, sliceAt(chunks.data, uintptr(i)*sliceSize), key, value)
	}

	return h
}

func (m *mapLayout) hashChunk(h uint64, chunk *sliceHeader, key, value *typePlan) uint64 {
	for i := range chunk.len {
		entry := unsafe.Add(chunk.data, uintptr(i)*m.entry)
		h = key.hash(h, unsafe.Add(entry, m.key))
		h = value.hash(h, unsafe.Add(entry, m.value))
	}

	return h
}
