package cardinal

import (
	"fmt"
	"iter"
	"math/bits"
	"reflect"
	"slices"

	"github.com/argus-labs/world-engine/pkg/assert"
	"github.com/rotisserie/eris"
)

// AnyComponent is implemented by every Component[T] handle and accepted by Query, With, and Without.
type AnyComponent interface {
	store() anyComponentStore
}

// Component is a typed, world-bound handle to one registered component store.
// Obtain a handle from World.RegisterComponent or World.Component; keeping it on a system struct or
// closure avoids runtime registry lookups and turns missing registrations into wiring-time errors.
//
// Get, MustGet, Set, and All return *T directly into stable-address storage so callers mutate
// fields in place without calling Set again. Pointers stay valid across entity creation, other
// entities' destruction, and adding or removing other components; they become invalid when this
// entity's T is removed, this entity is destroyed, or the world resets/restores (outside release
// builds, freed slots are quarantined and checked at end of tick for stale-pointer writes).
// EntityIDs are scoped to the world that created them; do not pass an EntityID from another world.
type Component[T any] struct {
	s *componentStore[T]
}

// Name returns the component's registered wire/snapshot name.
func (c Component[T]) Name() string {
	if c.s == nil {
		panicZeroHandle[T]("Component")
	}

	return c.s.Name()
}

// Len returns the number of live entities currently holding this component.
func (c Component[T]) Len() int {
	if c.s == nil {
		panicZeroHandle[T]("Component")
	}

	return c.s.Len()
}

// Has reports whether live entity eid currently holds this component.
func (c Component[T]) Has(eid EntityID) bool {
	if c.s == nil {
		panicZeroHandle[T]("Component")
	}

	return c.s.Has(eid)
}

// Get returns a mutable pointer to eid's component and true, or (nil, false) if eid is absent or
// does not hold this component. Mutating the returned pointer updates the component directly.
func (c Component[T]) Get(eid EntityID) (*T, bool) {
	if c.s == nil {
		panicZeroHandle[T]("Component")
	}

	return c.s.Get(eid)
}

// MustGet returns a mutable pointer to eid's component. It panics if eid is absent or does not
// hold this component. Use Get when the component or entity is optional.
func (c Component[T]) MustGet(eid EntityID) *T {
	if c.s == nil {
		panicZeroHandle[T]("Component")
	}

	ptr, err := c.s.GetOrErr(eid)
	if err != nil {
		panic(err)
	}

	return ptr
}

// Set attaches val to eid if absent, or replaces eid's existing value in place without changing
// its address, returning a mutable pointer to the stored value. It panics if eid is not alive.
//
// val is stored shallowly: do not attach the same slice backing array, map, or pointer to two
// entities or component fields (clone first), otherwise live and snapshot-restored worlds diverge.
func (c Component[T]) Set(eid EntityID, val T) *T {
	if c.s == nil {
		panicZeroHandle[T]("Component")
	}

	ptr, err := c.s.Set(eid, val)
	if err != nil {
		panic(err)
	}

	return ptr
}

// Remove detaches this component from eid, doing nothing if it is already absent on a live entity.
// It panics if eid is not alive.
func (c Component[T]) Remove(eid EntityID) {
	if c.s == nil {
		panicZeroHandle[T]("Component")
	}

	if err := c.s.Remove(eid); err != nil {
		panic(err)
	}
}

// All yields every live entity holding this component paired with a mutable pointer to its value,
// in deterministic ascending EntityID index order. Structural mutations during iteration are safe.
func (c Component[T]) All() iter.Seq2[EntityID, *T] {
	return func(yield func(EntityID, *T) bool) {
		if c.s == nil {
			panicZeroHandle[T]("Component")
		}

		c.s.Iter(yield)
	}
}

// Single returns the sole entity and mutable component pointer in this store, or ErrSingleNoResult /
// ErrSingleMultipleResult if the count is not 1.
func (c Component[T]) Single() (EntityID, *T, error) {
	if c.s == nil {
		panicZeroHandle[T]("Component")
	}

	return c.s.Single()
}

// Update invokes fn with a mutable pointer to eid's component if eid is alive and holds this
// component, returning true. Otherwise it does nothing and returns false.
func (c Component[T]) Update(eid EntityID, fn func(*T)) bool {
	if c.s == nil {
		panicZeroHandle[T]("Component")
	}

	ptr, ok := c.s.Get(eid)
	if !ok {
		return false
	}

	fn(ptr)

	return true
}

// GetOrSet returns a mutable pointer to eid's existing component, or attaches defaultVal if eid
// does not yet hold this component. Panics if eid is not alive.
func (c Component[T]) GetOrSet(eid EntityID, defaultVal T) *T {
	if c.s == nil {
		panicZeroHandle[T]("Component")
	}

	if ptr, ok := c.s.Get(eid); ok {
		return ptr
	}

	return c.Set(eid, defaultVal)
}

// Values returns a slice of copies of every live component value in ascending EntityID index order.
func (c Component[T]) Values() []T {
	if c.s == nil {
		panicZeroHandle[T]("Component")
	}

	out := make([]T, 0, c.s.Len())
	c.s.Iter(func(_ EntityID, ptr *T) bool {
		out = append(out, *ptr)
		return true
	})

	return out
}

// First returns the first live entity and mutable component pointer in ascending EntityID index
// order, or (0, nil, false) if the store is empty.
func (c Component[T]) First() (EntityID, *T, bool) {
	if c.s == nil {
		panicZeroHandle[T]("Component")
	}

	var (
		foundEID EntityID
		foundPtr *T
		found    bool
	)

	c.s.Iter(func(eid EntityID, ptr *T) bool {
		foundEID = eid
		foundPtr = ptr
		found = true

		return false
	})

	return foundEID, foundPtr, found
}

// Find returns the first live entity and mutable component pointer (in ascending EntityID index
// order) for which pred returns true, or (0, nil, false) if none match.
func (c Component[T]) Find(pred func(EntityID, *T) bool) (EntityID, *T, bool) {
	if c.s == nil {
		panicZeroHandle[T]("Component")
	}

	var (
		foundEID EntityID
		foundPtr *T
		found    bool
	)

	c.s.Iter(func(eid EntityID, ptr *T) bool {
		if pred(eid, ptr) {
			foundEID = eid
			foundPtr = ptr
			found = true

			return false
		}

		return true
	})

	return foundEID, foundPtr, found
}

func (c Component[T]) store() anyComponentStore {
	if c.s == nil {
		return nil
	}

	return c.s
}

func (c Component[T]) bindFromWorld(w *World, tag string) any {
	if c.s != nil {
		return nil
	}

	rejectHandleTag(tag)

	return w.Component[T]()
}

//go:noinline
func panicZeroHandle[T any](kind string) {
	panic(fmt.Sprintf(
		"cardinal: zero %s[%T] handle; obtain one from World.Register%s or World.%s",
		kind, *new(T), kind, kind,
	))
}

const (
	slabShift = 6
	slabSize  = 1 << slabShift // 64 component slots per stable slab
	slabMask  = slabSize - 1

	sparsePageShift = 10
	sparsePageSize  = 1 << sparsePageShift // 1024 entity slots per sparse page (4 KiB)
	sparsePageMask  = sparsePageSize - 1

	noSlot = ^uint32(0)
)

// anyComponentStore is the type-erased view of a component store used by multi-component queries.
type anyComponentStore interface {
	ownerState() *ecsState
	componentID() componentID
	presenceBits() []uint64
	presenceSummary() []uint64
	// structVersion grows whenever an entity gains or loses this component, including on Destroy.
	// Reset and Restore also bump it, alongside ecsState.resetEpoch. It never decreases.
	structVersion() uint64
	hasIndex(idx uint32) bool
	Len() int
	Name() string
}

// abstractStore adds internal lifecycle and serialization hooks used by ecsState.
type abstractStore interface {
	anyComponentStore

	removeUnchecked(idx uint32)
	encodeIndex(idx uint32) ([]byte, error)
	decodeIndex(idx uint32, data []byte) error
	resetData()
	swapData(other abstractStore)
	newEmpty(ws *ecsState) abstractStore
	flushTickQuarantine()
	releaseIdleSlabs()
	checkAliasesInto(tr *aliasTracker) error
	checkInvariants(expectedEntities map[uint32]struct{}) error
}

type storeFactory func(ws *ecsState, cid componentID, name string) abstractStore

// storeData holds the resettable storage of componentStore[T] so fromProto can build a fresh store and
// atomically swap it into the live *componentStore[T] without invalidating existing caller handles.
type storeData[T any] struct {
	// Stable-address slabs: a *[64]T never moves. Pointers into a slab remain valid until that
	// entity's component is removed/destroyed or the world is reset/restored. releaseIdleSlabs sets
	// a slab whose slots have all been free for a whole sweep interval to nil.
	slabs []*[slabSize]T
	// releasedSlabs lists the released (nil) slabs. Their slots are in neither freeSlots nor the
	// quarantine; allocSlotSlow reallocates one before growing past nextSlot.
	releasedSlabs []uint32
	// freeLow is the lowest len(freeSlots) since the last sweep. freeSlots is a stack, so
	// freeSlots[:freeLow] holds the slots that stayed free for the whole interval.
	freeLow    int
	nextSlot   uint32
	freeSlots  []uint32
	quarantine storeQuarantine
	count      int

	// Entity index -> data slot index, paged so sparse components allocate only for populated ranges.
	sparse []*[sparsePageSize]uint32

	// 2-level presence bitset indexed by entity index:
	//   bits[w] bit b is 1 iff entity index (w*64 + b) holds this component.
	//   summary[g] bit w is 1 iff bits[g*64 + w] != 0 (each summary word spans 4,096 entities).
	bits    []uint64
	summary []uint64

	// Cached backing entity for Singleton[T]; cleared automatically on resetData and swapData.
	singletonEID EntityID

	version uint64
}

// Store holds all instances of component type T in one world.
//
// Component values live in fixed-size [64]T slabs backed by a per-store freelist (no swap-remove,
// no backing-array reallocation). Callers receive *T directly and mutate fields in place without
// calling Set again. Pointers stay valid across entity creation, other entities' destruction, and
// adding/removing other components; they become invalid only when this entity's T is removed, this
// entity is destroyed, or the world resets/restores.
//
// Removed slots are zeroed at once so their referents can be collected. A slab whose slots have all
// been free for a whole sweep interval is released at the end of a tick, and its slots leave the
// freelist (see ecsState.releaseIdleSlabs); a slab holding any live value stays, because values
// never move. Sparse pages and presence bits follow the high-water mark. Reset and Restore rebuild
// the store sized to the live entities.
type componentStore[T any] struct {
	ws             *ecsState
	cid            componentID
	name           string
	hasMutableRefs bool
	data           storeData[T]
}

var _ abstractStore = (*componentStore[struct{}])(nil)

func newComponentStore[T any](ws *ecsState, cid componentID, name string) *componentStore[T] {
	return &componentStore[T]{
		ws:             ws,
		cid:            cid,
		name:           name,
		hasMutableRefs: typeHasMutableRefs(reflect.TypeFor[T]()),
	}
}

func newStoreFactory[T any]() storeFactory {
	return func(ws *ecsState, cid componentID, name string) abstractStore {
		return newComponentStore[T](ws, cid, name)
	}
}

// Name returns the component's registered name.
func (s *componentStore[T]) Name() string { return s.name }

// Len returns the number of live entities currently holding this component.
func (s *componentStore[T]) Len() int { return s.data.count }

func (s *componentStore[T]) ownerState() *ecsState     { return s.ws }
func (s *componentStore[T]) componentID() componentID  { return s.cid }
func (s *componentStore[T]) presenceBits() []uint64    { return s.data.bits }
func (s *componentStore[T]) presenceSummary() []uint64 { return s.data.summary }
func (s *componentStore[T]) structVersion() uint64     { return s.data.version }

func (s *componentStore[T]) hasIndex(idx uint32) bool {
	wordIdx := idx >> slabShift
	if int(wordIdx) >= len(s.data.bits) {
		return false
	}

	return s.data.bits[wordIdx]&(uint64(1)<<(idx&slabMask)) != 0
}

func (s *componentStore[T]) slotOf(idx uint32) (uint32, bool) {
	pageIdx := idx >> sparsePageShift
	if int(pageIdx) >= len(s.data.sparse) {
		return 0, false
	}

	page := s.data.sparse[pageIdx]
	if page == nil {
		return 0, false
	}

	slot := page[idx&sparsePageMask]
	if slot == noSlot {
		return 0, false
	}

	return slot, true
}

// slotPtrUnchecked returns a pointer to idx's component value. The caller must have already verified
// that idx currently holds this component.
func (s *componentStore[T]) slotPtrUnchecked(idx uint32) *T {
	slot := s.data.sparse[idx>>sparsePageShift][idx&sparsePageMask]
	assert.That(slot != noSlot, "missing slot for present component")

	return &s.data.slabs[slot>>slabShift][slot&slabMask]
}

// Get returns a mutable pointer to eid's component value and true, or (nil, false) if eid is not
// alive or does not hold this component.
func (s *componentStore[T]) Get(eid EntityID) (*T, bool) {
	if !s.ws.alive(eid) {
		return nil, false
	}

	slot, ok := s.slotOf(eid.index())
	if !ok {
		return nil, false
	}

	return &s.data.slabs[slot>>slabShift][slot&slabMask], true
}

// GetOrErr returns a mutable pointer to eid's component value, or a descriptive error if eid is
// dead or lacks this component.
func (s *componentStore[T]) GetOrErr(eid EntityID) (*T, error) {
	if !s.ws.alive(eid) {
		return nil, eris.Wrapf(errEntityNotFound, "entity %v", eid)
	}

	slot, ok := s.slotOf(eid.index())
	if !ok {
		return nil, eris.Wrapf(errComponentNotPresent, "entity %v lacks component %s", eid, s.name)
	}

	return &s.data.slabs[slot>>slabShift][slot&slabMask], nil
}

// Has reports whether live entity eid currently holds this component.
func (s *componentStore[T]) Has(eid EntityID) bool {
	if !s.ws.alive(eid) {
		return false
	}

	return s.hasIndex(eid.index())
}

// Set attaches val to eid if absent, or replaces eid's existing value in place without moving its
// slot address. Returns a pointer to the stored component, or errEntityNotFound if eid is dead.
func (s *componentStore[T]) Set(eid EntityID, val T) (*T, error) {
	if !s.ws.alive(eid) {
		return nil, eris.Wrapf(errEntityNotFound, "entity %v", eid)
	}

	return s.setUnchecked(eid.index(), val), nil
}

func (s *componentStore[T]) setUnchecked(idx uint32, val T) *T {
	if slot, exists := s.slotOf(idx); exists {
		ptr := &s.data.slabs[slot>>slabShift][slot&slabMask]
		*ptr = val

		return ptr
	}

	// Slot allocation is written out here rather than in a helper so the common paths stay inline.
	var slot uint32

	if n := len(s.data.freeSlots) - 1; n >= 0 {
		slot = s.data.freeSlots[n]
		s.data.freeSlots = s.data.freeSlots[:n]

		if n < s.data.freeLow {
			s.data.freeLow = n
		}
	} else if len(s.data.releasedSlabs) == 0 {
		slot = s.growSlot()
	} else {
		slot = s.reuseReleasedSlab()
	}

	s.setSparse(idx, slot)

	ptr := &s.data.slabs[slot>>slabShift][slot&slabMask]
	*ptr = val

	s.setPresenceBit(idx)
	s.ws.setEntityComponentBit(idx, s.cid)
	s.data.count++
	s.data.version++
	s.ws.structVersion++

	return ptr
}

// growSlot hands out the never-used slot at nextSlot, adding a slab when it starts a new one.
// Callers must first reuse released slabs, so the slab at nextSlot is never a released one.
func (s *componentStore[T]) growSlot() uint32 {
	slot := s.data.nextSlot

	slabIdx := int(slot >> slabShift)
	if slabIdx >= len(s.data.slabs) {
		s.data.slabs = append(s.data.slabs, new([slabSize]T))
	}

	s.data.nextSlot++

	return slot
}

// reuseReleasedSlab reallocates the most recently released slab, frees its other slots, and hands
// out its first slot. Callers use it only when the freelist is empty.
func (s *componentStore[T]) reuseReleasedSlab() uint32 {
	n := len(s.data.releasedSlabs) - 1
	slabIdx := s.data.releasedSlabs[n]
	s.data.releasedSlabs = s.data.releasedSlabs[:n]
	s.data.slabs[slabIdx] = new([slabSize]T)

	// Push in descending order so the slab's lowest slots are handed out first.
	first := slabIdx << slabShift
	for k := uint32(s.slabAllocated(int(slabIdx))) - 1; k > 0; k-- { //nolint:gosec // at most slabSize
		s.data.freeSlots = append(s.data.freeSlots, first+k)
	}

	return first
}

// releaseIdleSlabs releases slabs whose allocated slots have all been free since the previous
// sweep, moves their slots from freeSlots to releasedSlabs, then starts a new interval.
func (s *componentStore[T]) releaseIdleSlabs() {
	stable := s.data.freeSlots[:s.data.freeLow]
	s.data.freeLow = len(s.data.freeSlots)

	if len(stable) == 0 {
		return
	}

	free := make([]uint8, len(s.data.slabs))
	for _, slot := range stable {
		free[slot>>slabShift]++
	}

	released := false

	for i, n := range free {
		if n != 0 && int(n) == s.slabAllocated(i) {
			s.data.slabs[i] = nil
			s.data.releasedSlabs = append(s.data.releasedSlabs, uint32(i))
			released = true
		}
	}

	if !released {
		return
	}

	// A released slab's slots all sit in the stable prefix, so dropping them keeps the stack order
	// and leaves no slot of a released slab in freeSlots.
	kept := s.data.freeSlots[:0]
	for _, slot := range s.data.freeSlots {
		if s.data.slabs[slot>>slabShift] != nil {
			kept = append(kept, slot)
		}
	}

	if cap(kept) > 2*len(kept)+slabSize {
		kept = slices.Clone(kept)
	}

	s.data.freeSlots = kept
	s.data.freeLow = len(kept)
}

// slabAllocated returns how many of slab i's slots have been handed out at least once.
func (s *componentStore[T]) slabAllocated(i int) int {
	return min(slabSize, int(s.data.nextSlot)-i*slabSize)
}

func (s *componentStore[T]) setSparse(idx, slot uint32) {
	pageIdx := int(idx >> sparsePageShift)
	if pageIdx >= len(s.data.sparse) {
		grown := make([]*[sparsePageSize]uint32, pageIdx+1)
		copy(grown, s.data.sparse)
		s.data.sparse = grown
	}

	page := s.data.sparse[pageIdx]
	if page == nil {
		page = new([sparsePageSize]uint32)
		for i := range page {
			page[i] = noSlot
		}

		s.data.sparse[pageIdx] = page
	}

	page[idx&sparsePageMask] = slot
}

func (s *componentStore[T]) setPresenceBit(idx uint32) {
	wordIdx := int(idx >> slabShift)
	if wordIdx >= len(s.data.bits) {
		newLen := max(len(s.data.bits)*2, wordIdx+1)
		grown := make([]uint64, newLen)
		copy(grown, s.data.bits)
		s.data.bits = grown
	}

	s.data.bits[wordIdx] |= uint64(1) << (idx & slabMask)

	sumIdx := wordIdx >> slabShift
	if sumIdx >= len(s.data.summary) {
		newLen := max(len(s.data.summary)*2, sumIdx+1)
		grown := make([]uint64, newLen)
		copy(grown, s.data.summary)
		s.data.summary = grown
	}

	s.data.summary[sumIdx] |= uint64(1) << (wordIdx & slabMask)
}

// Remove detaches this component from eid. Removing an absent component on a live entity is a
// no-op. Returns errEntityNotFound if eid is dead.
func (s *componentStore[T]) Remove(eid EntityID) error {
	if !s.ws.alive(eid) {
		return eris.Wrapf(errEntityNotFound, "entity %v", eid)
	}

	idx := eid.index()
	if !s.hasIndex(idx) {
		return nil
	}

	s.removeUnchecked(idx)
	s.ws.clearEntityComponentBit(idx, s.cid)
	s.ws.structVersion++

	return nil
}

// removeUnchecked removes idx from this store's slab, sparse page, and presence bitset.
// Caller is responsible for clearing the entity's component bit (or clearing the whole entity on
// Destroy) and updating ws.structVersion.
func (s *componentStore[T]) removeUnchecked(idx uint32) {
	slot, exists := s.slotOf(idx)
	if !exists {
		return
	}

	// Zero the vacated slot immediately so GC can reclaim strings, slices, maps, or pointers.
	var zero T

	s.data.slabs[slot>>slabShift][slot&slabMask] = zero

	s.data.sparse[idx>>sparsePageShift][idx&sparsePageMask] = noSlot
	s.quarantineSlot(slot)

	wordIdx := idx >> slabShift
	s.data.bits[wordIdx] &^= uint64(1) << (idx & slabMask)

	if s.data.bits[wordIdx] == 0 {
		s.data.summary[wordIdx>>slabShift] &^= uint64(1) << (wordIdx & slabMask)
	}

	s.data.count--
	s.data.version++
}

// All iterates every live entity holding this component in deterministic ascending EntityID index
// order. Structural mutations during iteration are safe: entities that stop matching or are
// destroyed are skipped, and entities created or attached during iteration are not visited.
func (s *componentStore[T]) All() iter.Seq2[EntityID, *T] {
	return func(yield func(EntityID, *T) bool) {
		s.Iter(yield)
	}
}

// Iter invokes yield for every live entity holding this component in deterministic ascending
// EntityID index order. Separated from All so callers ranging over All inline the wrapper closure
// with zero heap allocations.
func (s *componentStore[T]) Iter(yield func(EntityID, *T) bool) {
	if s.data.count == 0 {
		return
	}

	ws := s.ws
	startVersion := s.data.version
	startReset := ws.resetEpoch
	startEpoch := ws.epoch

	var stack [stackWordBufSize]bitWord

	n, pooled := snapshotSingleStoreWords(s, &stack)

	var words []bitWord

	if pooled != nil {
		defer ws.putWordBuf(pooled)

		words = pooled.words
	} else {
		words = stack[:n]
	}

	for _, bw := range words {
		base := bw.wordIdx << slabShift
		mask := bw.mask

		if s.data.version == startVersion && ws.resetEpoch == startReset {
			var stopped bool

			mask, stopped = s.iterFast(base, mask, startVersion, startReset, yield)
			if stopped {
				return
			}

			if mask == 0 {
				continue
			}
		}

		if !s.iterSlow(base, mask, startReset, startEpoch, yield) {
			return
		}
	}
}

func (s *componentStore[T]) iterFast(
	base uint32, mask uint64, startVersion, startReset uint64,
	yield func(EntityID, *T) bool,
) (uint64, bool) {
	ws := s.ws

	for mask != 0 {
		bit := uint32(bits.TrailingZeros64(mask)) //nolint:gosec // 0..63
		mask &= mask - 1
		idx := base + bit
		eid := newEntityID(idx, ws.entities[idx].generation)

		if !yield(eid, s.slotPtrUnchecked(idx)) {
			return 0, true
		}

		if s.data.version != startVersion || ws.resetEpoch != startReset {
			break
		}
	}

	return mask, false
}

func (s *componentStore[T]) iterSlow(
	base uint32, mask uint64, startReset, startEpoch uint64,
	yield func(EntityID, *T) bool,
) bool {
	ws := s.ws

	for mask != 0 {
		if ws.resetEpoch != startReset {
			return false
		}

		bit := uint32(bits.TrailingZeros64(mask)) //nolint:gosec // 0..63
		mask &= mask - 1
		idx := base + bit

		if !s.stillMatchesAtEpoch(idx, startEpoch) {
			continue
		}

		eid := newEntityID(idx, ws.entities[idx].generation)
		if !yield(eid, s.slotPtrUnchecked(idx)) {
			return false
		}
	}

	return true
}

func (s *componentStore[T]) stillMatchesAtEpoch(idx uint32, startEpoch uint64) bool {
	if int(idx) >= len(s.ws.entities) {
		return false
	}

	rec := s.ws.entities[idx]
	if !rec.alive || rec.born > startEpoch {
		return false
	}

	return s.hasIndex(idx)
}

// Single returns the single entity and component in this store, or ErrSingleNoResult /
// ErrSingleMultipleResult if count != 1.
func (s *componentStore[T]) Single() (EntityID, *T, error) {
	if s.data.count == 0 {
		return 0, nil, ErrSingleNoResult
	}

	if s.data.count > 1 {
		return 0, nil, ErrSingleMultipleResult
	}

	for g, sumWord := range s.data.summary {
		if sumWord == 0 {
			continue
		}

		wOffset := bits.TrailingZeros64(sumWord)
		wordIdx := g*slabSize + wOffset
		mask := s.data.bits[wordIdx]
		bit := bits.TrailingZeros64(mask)
		idx := uint32(wordIdx*slabSize + bit) //nolint:gosec // bounded by maxEntityIndex
		eid := newEntityID(idx, s.ws.entities[idx].generation)

		return eid, s.slotPtrUnchecked(idx), nil
	}

	assert.That(false, "store count was 1 but presence bitset was empty")

	return 0, nil, ErrSingleNoResult
}

func (s *componentStore[T]) encodeIndex(idx uint32) ([]byte, error) {
	ptr := s.slotPtrUnchecked(idx)

	data, err := serializeValue(*ptr)
	if err != nil {
		return nil, eris.Wrapf(err, "failed to serialize component %q", s.name)
	}

	return data, nil
}

func (s *componentStore[T]) decodeIndex(idx uint32, data []byte) error {
	var val T
	if err := deserializeValue(data, &val); err != nil {
		return eris.Wrapf(err, "failed to deserialize component %q", s.name)
	}

	s.setUnchecked(idx, val)

	return nil
}

func (s *componentStore[T]) resetData() {
	nextVersion := s.data.version + 1
	s.data = storeData[T]{version: nextVersion}
}

func (s *componentStore[T]) swapData(other abstractStore) {
	otherStore, ok := other.(*componentStore[T])
	assert.That(ok, "swapData store type mismatch")

	nextVersion := s.data.version + 1
	s.data = otherStore.data
	s.data.version = nextVersion
}

func (s *componentStore[T]) newEmpty(ws *ecsState) abstractStore {
	return newComponentStore[T](ws, s.cid, s.name)
}

func (s *componentStore[T]) checkAliasesInto(tr *aliasTracker) error {
	if !s.hasMutableRefs || s.data.count == 0 {
		return nil
	}

	for g, sumWord := range s.data.summary {
		for sumWord != 0 {
			wBit := bits.TrailingZeros64(sumWord)
			sumWord &= sumWord - 1
			wordIdx := g*slabSize + wBit
			mask := s.data.bits[wordIdx]

			for mask != 0 {
				bit := bits.TrailingZeros64(mask)
				mask &= mask - 1
				idx := uint32(wordIdx*slabSize + bit) //nolint:gosec // bounded by maxEntityIndex
				eid := newEntityID(idx, s.ws.entities[idx].generation)
				ptr := s.slotPtrUnchecked(idx)

				if err := tr.scanValue(reflect.ValueOf(ptr).Elem(), eid, s.name, ""); err != nil {
					return err
				}
			}
		}
	}

	return nil
}

func (s *componentStore[T]) checkInvariants(expectedEntities map[uint32]struct{}) error {
	if len(expectedEntities) != s.data.count {
		return eris.Errorf("store %s: count=%d != expected entity mask count=%d",
			s.name, s.data.count, len(expectedEntities))
	}

	// Free and quarantined slots must be unique and within [0, nextSlot).
	freeSeen := make(map[uint32]struct{}, len(s.data.freeSlots)+s.data.quarantine.len())
	for _, slot := range s.data.freeSlots {
		if slot >= s.data.nextSlot {
			return eris.Errorf("store %s: free slot %d >= nextSlot %d", s.name, slot, s.data.nextSlot)
		}

		if _, dup := freeSeen[slot]; dup {
			return eris.Errorf("store %s: duplicate free slot %d", s.name, slot)
		}

		freeSeen[slot] = struct{}{}
	}

	var quarantineErr error

	s.data.quarantine.forEach(func(slot uint32) {
		if quarantineErr != nil {
			return
		}

		if slot >= s.data.nextSlot {
			quarantineErr = eris.Errorf("store %s: quarantined slot %d >= nextSlot %d", s.name, slot, s.data.nextSlot)
			return
		}

		if _, dup := freeSeen[slot]; dup {
			quarantineErr = eris.Errorf("store %s: duplicate quarantined slot %d", s.name, slot)
			return
		}

		freeSeen[slot] = struct{}{}
	})

	if quarantineErr != nil {
		return quarantineErr
	}

	released, err := s.checkSlabInvariants(freeSeen)
	if err != nil {
		return err
	}

	if int(s.data.nextSlot) != s.data.count+len(s.data.freeSlots)+s.data.quarantine.len()+released {
		return eris.Errorf("store %s: nextSlot=%d != count(%d) + free(%d) + quarantine(%d) + released(%d)",
			s.name, s.data.nextSlot, s.data.count, len(s.data.freeSlots), s.data.quarantine.len(), released)
	}

	if err := s.checkBitsetSummaryInvariants(); err != nil {
		return err
	}

	return s.checkSparseAndPresenceInvariants(expectedEntities, freeSeen)
}

// checkSlabInvariants checks that the slab count covers nextSlot, that releasedSlabs lists exactly
// the nil slabs, that no free or quarantined slot is in one, and that freeLow is within freeSlots.
// It returns how many slots the released slabs hold.
func (s *componentStore[T]) checkSlabInvariants(freeSeen map[uint32]struct{}) (int, error) {
	wantSlabs := int((s.data.nextSlot + slabMask) >> slabShift)
	if len(s.data.slabs) != wantSlabs {
		return 0, eris.Errorf("store %s: %d slabs for nextSlot %d, want %d",
			s.name, len(s.data.slabs), s.data.nextSlot, wantSlabs)
	}

	if s.data.freeLow > len(s.data.freeSlots) {
		return 0, eris.Errorf("store %s: freeLow %d > %d free slots", s.name, s.data.freeLow, len(s.data.freeSlots))
	}

	listed := make(map[uint32]struct{}, len(s.data.releasedSlabs))
	released := 0

	for _, i := range s.data.releasedSlabs {
		if int(i) >= len(s.data.slabs) || s.data.slabs[i] != nil {
			return 0, eris.Errorf("store %s: released slab %d is not a nil slab", s.name, i)
		}

		if _, dup := listed[i]; dup {
			return 0, eris.Errorf("store %s: slab %d released twice", s.name, i)
		}

		listed[i] = struct{}{}
		released += s.slabAllocated(int(i))
	}

	for i, slab := range s.data.slabs {
		if _, ok := listed[uint32(i)]; slab == nil && !ok {
			return 0, eris.Errorf("store %s: slab %d is nil but not released", s.name, i)
		}
	}

	for slot := range freeSeen {
		if s.data.slabs[slot>>slabShift] == nil {
			return 0, eris.Errorf("store %s: free or quarantined slot %d is in released slab", s.name, slot)
		}
	}

	return released, nil
}

func (s *componentStore[T]) checkBitsetSummaryInvariants() error {
	for w, word := range s.data.bits {
		sumIdx := w >> slabShift
		sumBit := uint64(1) << (w & slabMask)
		hasSummary := sumIdx < len(s.data.summary) && s.data.summary[sumIdx]&sumBit != 0

		if (word != 0) != hasSummary {
			return eris.Errorf("store %s: summary mismatch at word %d (word=%x)", s.name, w, word)
		}
	}

	for g, sumWord := range s.data.summary {
		for m := sumWord; m != 0; {
			bit := bits.TrailingZeros64(m)
			m &= m - 1
			w := g*slabSize + bit

			if w >= len(s.data.bits) {
				return eris.Errorf("store %s: summary bit %d beyond bits len %d", s.name, w, len(s.data.bits))
			}

			if s.data.bits[w] == 0 {
				return eris.Errorf("store %s: summary bit set for zero word %d", s.name, w)
			}
		}
	}

	return nil
}

func (s *componentStore[T]) checkSparseAndPresenceInvariants(
	expectedEntities map[uint32]struct{}, freeSeen map[uint32]struct{},
) error {
	usedSlots := make(map[uint32]uint32, s.data.count)
	bitCount := 0

	for w, word := range s.data.bits {
		for m := word; m != 0; {
			bit := bits.TrailingZeros64(m)
			m &= m - 1
			idx := uint32(w*slabSize + bit) //nolint:gosec // bounded by maxEntityIndex
			bitCount++

			if err := s.checkPresenceBit(idx, expectedEntities, freeSeen, usedSlots); err != nil {
				return err
			}
		}
	}

	if len(expectedEntities) != bitCount {
		return eris.Errorf("store %s: presence bitset count=%d != expected=%d",
			s.name, bitCount, len(expectedEntities))
	}

	return s.checkSparsePages()
}

func (s *componentStore[T]) checkPresenceBit(
	idx uint32,
	expectedEntities map[uint32]struct{},
	freeSeen map[uint32]struct{},
	usedSlots map[uint32]uint32,
) error {
	if _, want := expectedEntities[idx]; !want {
		return eris.Errorf("store %s: bit set for entity index %d not in entity mask", s.name, idx)
	}

	slot, ok := s.slotOf(idx)
	if !ok {
		return eris.Errorf("store %s: bit set for entity index %d but missing sparse slot", s.name, idx)
	}

	if slot >= s.data.nextSlot {
		return eris.Errorf("store %s: slot %d out of range", s.name, slot)
	}

	if _, isFree := freeSeen[slot]; isFree {
		return eris.Errorf("store %s: entity index %d uses free slot %d", s.name, idx, slot)
	}

	if s.data.slabs[slot>>slabShift] == nil {
		return eris.Errorf("store %s: entity index %d uses slot %d in a released slab", s.name, idx, slot)
	}

	if prevIdx, dup := usedSlots[slot]; dup {
		return eris.Errorf("store %s: entity indices %d and %d share slot %d", s.name, prevIdx, idx, slot)
	}

	usedSlots[slot] = idx

	return nil
}

func (s *componentStore[T]) checkSparsePages() error {
	for pageIdx, page := range s.data.sparse {
		if page == nil {
			continue
		}

		for offset, slot := range page {
			if slot == noSlot {
				continue
			}

			idx := uint32(pageIdx*sparsePageSize + offset)
			if !s.hasIndex(idx) {
				return eris.Errorf("store %s: sparse entry for %d has no presence bit", s.name, idx)
			}
		}
	}

	return nil
}
