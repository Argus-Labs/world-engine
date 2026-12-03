package cardinal

import (
	"iter"
	"math/bits"
	"reflect"
	"slices"

	"github.com/argus-labs/world-engine/pkg/assert"
	"github.com/rotisserie/eris"
)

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
	presence() *storeBitset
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

// storeBitset is the part of a component store that queries read: which entities hold the
// component, how many, and a version. It does not depend on the component type, so one query engine
// serves every store.
type storeBitset struct {
	// 2-level presence bitset indexed by entity index:
	//   bits[w] bit b is 1 iff entity index (w*64 + b) holds this component.
	//   summary[g] bit w is 1 iff bits[g*64 + w] != 0 (each summary word spans 4,096 entities).
	bits    []uint64
	summary []uint64
	count   int

	// version grows whenever an entity gains or loses this component, including on Destroy.
	// Reset and Restore also bump it, alongside ecsState.resetEpoch. It never decreases.
	version uint64
}

func (b *storeBitset) has(idx uint32) bool {
	wordIdx := idx >> slabShift
	if int(wordIdx) >= len(b.bits) {
		return false
	}

	return b.bits[wordIdx]&(uint64(1)<<(idx&slabMask)) != 0
}

// storeData holds the resettable storage of componentStore[T] so fromProto can build a fresh store and
// atomically swap it into the live *componentStore[T] without invalidating existing caller handles.
type storeData[T any] struct {
	storeBitset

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

	// Entity index -> data slot index, paged so sparse components allocate only for populated ranges.
	sparse []*[sparsePageSize]uint32

	// Cached backing entity for Singleton[T]; cleared automatically on resetData and swapData.
	singletonEID EntityID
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

// Name returns the component's registered name.
func (s *componentStore[T]) Name() string { return s.name }

// Len returns the number of live entities currently holding this component.
func (s *componentStore[T]) Len() int { return s.data.count }

func (s *componentStore[T]) ownerState() *ecsState    { return s.ws }
func (s *componentStore[T]) componentID() componentID { return s.cid }
func (s *componentStore[T]) presence() *storeBitset   { return &s.data.storeBitset }
func (s *componentStore[T]) hasIndex(idx uint32) bool { return s.data.has(idx) }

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

// valueAt returns a pointer to the component value in slot, as returned by slotOf.
func (s *componentStore[T]) valueAt(slot uint32) *T {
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
// with zero heap allocations. It mirrors querySpec.Iter for one store, but yields values directly
// and skips building a spec, which measurably slows this hottest loop.
func (s *componentStore[T]) Iter(yield func(EntityID, *T) bool) {
	if s.data.count == 0 {
		return
	}

	ws := s.ws
	startVersion := s.data.version
	startReset := ws.resetEpoch
	startEpoch := ws.epoch

	var stack [stackWordBufSize]bitWord

	n, pooled := s.snapshotWords(&stack)

	var words []bitWord

	if pooled != nil {
		defer putWordBuf(pooled)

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

// snapshotWords is querySpec.snapshotWords for this store alone.
func (s *componentStore[T]) snapshotWords(stack *[stackWordBufSize]bitWord) (int, *wordSnapshotBuf) {
	n := 0

	var pooled *wordSnapshotBuf

	for g, sumWord := range s.data.summary {
		for sumWord != 0 {
			wBit := bits.TrailingZeros64(sumWord)
			sumWord &= sumWord - 1
			wordIdx := g*slabSize + wBit
			n, pooled = pushBitWord(stack, n, pooled, bitWord{
				wordIdx: uint32(wordIdx), //nolint:gosec // bounded by maxEntityIndex
				mask:    s.data.bits[wordIdx],
			})
		}
	}

	return n, pooled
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
