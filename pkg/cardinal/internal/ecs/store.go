package ecs

import (
	"iter"
	"math/bits"
	"reflect"

	"github.com/argus-labs/world-engine/pkg/assert"
	"github.com/argus-labs/world-engine/pkg/cardinal/internal/schema"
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

// AnyStore is the type-erased view of a component store used by multi-component queries.
type AnyStore interface {
	worldState() *worldState
	componentID() ComponentID
	presenceBits() []uint64
	presenceSummary() []uint64
	hasIndex(idx uint32) bool
	Len() int
	Name() string
}

// abstractStore adds internal lifecycle and serialization hooks used by worldState.
type abstractStore interface {
	AnyStore

	removeUnchecked(idx uint32)
	encodeIndex(idx uint32) ([]byte, error)
	decodeIndex(idx uint32, data []byte) error
	resetData()
	swapData(other abstractStore)
	newEmpty(ws *worldState) abstractStore
	flushTickQuarantine()
	checkAliasesInto(tr *aliasTracker) error
	checkInvariants(expectedEntities map[uint32]struct{}) error
}

type storeFactory func(ws *worldState, cid ComponentID, name string) abstractStore

// storeData holds the resettable storage of Store[T] so fromProto can build a fresh store and
// atomically swap it into the live *Store[T] without invalidating existing caller handles.
type storeData[T any] struct {
	// Stable-address slabs: each *[64]T is allocated once and never moved or reallocated.
	// Pointers into a slab remain valid until that entity's component is removed/destroyed or
	// the world is reset/restored.
	slabs      []*[slabSize]T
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

	version uint64
}

// Store holds all instances of component type T in one world.
//
// Component values live in fixed-size [64]T slabs backed by a per-store freelist (no swap-remove,
// no backing-array reallocation). Callers receive *T directly and mutate fields in place without
// calling Set again. Pointers stay valid across entity creation, other entities' destruction, and
// adding/removing other components; they become invalid only when this entity's T is removed, this
// entity is destroyed, or the world resets/restores.
type Store[T any] struct {
	ws             *worldState
	cid            ComponentID
	name           string
	hasMutableRefs bool
	data           storeData[T]
}

var _ abstractStore = (*Store[struct{}])(nil)

func newStore[T any](ws *worldState, cid ComponentID, name string) *Store[T] {
	return &Store[T]{
		ws:             ws,
		cid:            cid,
		name:           name,
		hasMutableRefs: typeHasMutableRefs(reflect.TypeFor[T]()),
	}
}

func newStoreFactory[T any]() storeFactory {
	return func(ws *worldState, cid ComponentID, name string) abstractStore {
		return newStore[T](ws, cid, name)
	}
}

// Name returns the component's registered name.
func (s *Store[T]) Name() string { return s.name }

// Len returns the number of live entities currently holding this component.
func (s *Store[T]) Len() int { return s.data.count }

func (s *Store[T]) worldState() *worldState   { return s.ws }
func (s *Store[T]) componentID() ComponentID  { return s.cid }
func (s *Store[T]) presenceBits() []uint64    { return s.data.bits }
func (s *Store[T]) presenceSummary() []uint64 { return s.data.summary }

func (s *Store[T]) hasIndex(idx uint32) bool {
	wordIdx := idx >> slabShift
	if int(wordIdx) >= len(s.data.bits) {
		return false
	}

	return s.data.bits[wordIdx]&(uint64(1)<<(idx&slabMask)) != 0
}

func (s *Store[T]) slotOf(idx uint32) (uint32, bool) {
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

// SlotPtrUnchecked returns a pointer to idx's component value. The caller must have already verified
// that idx currently holds this component.
func (s *Store[T]) SlotPtrUnchecked(idx uint32) *T {
	slot := s.data.sparse[idx>>sparsePageShift][idx&sparsePageMask]
	assert.That(slot != noSlot, "missing slot for present component")

	return &s.data.slabs[slot>>slabShift][slot&slabMask]
}

// Get returns a mutable pointer to eid's component value and true, or (nil, false) if eid is not
// alive or does not hold this component.
func (s *Store[T]) Get(eid EntityID) (*T, bool) {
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
func (s *Store[T]) GetOrErr(eid EntityID) (*T, error) {
	if !s.ws.alive(eid) {
		return nil, eris.Wrapf(ErrEntityNotFound, "entity %v", eid)
	}

	slot, ok := s.slotOf(eid.index())
	if !ok {
		return nil, eris.Wrapf(ErrComponentNotPresent, "entity %v lacks component %s", eid, s.name)
	}

	return &s.data.slabs[slot>>slabShift][slot&slabMask], nil
}

// Has reports whether live entity eid currently holds this component.
func (s *Store[T]) Has(eid EntityID) bool {
	if !s.ws.alive(eid) {
		return false
	}

	return s.hasIndex(eid.index())
}

// Set attaches val to eid if absent, or replaces eid's existing value in place without moving its
// slot address. Returns a pointer to the stored component, or ErrEntityNotFound if eid is dead.
func (s *Store[T]) Set(eid EntityID, val T) (*T, error) {
	if !s.ws.alive(eid) {
		return nil, eris.Wrapf(ErrEntityNotFound, "entity %v", eid)
	}

	return s.setUnchecked(eid.index(), val), nil
}

func (s *Store[T]) setUnchecked(idx uint32, val T) *T {
	if slot, exists := s.slotOf(idx); exists {
		ptr := &s.data.slabs[slot>>slabShift][slot&slabMask]
		*ptr = val

		return ptr
	}

	slot := s.allocSlot()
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

func (s *Store[T]) allocSlot() uint32 {
	if n := len(s.data.freeSlots); n > 0 {
		slot := s.data.freeSlots[n-1]
		s.data.freeSlots = s.data.freeSlots[:n-1]

		return slot
	}

	slot := s.data.nextSlot

	slabIdx := int(slot >> slabShift)
	if slabIdx >= len(s.data.slabs) {
		s.data.slabs = append(s.data.slabs, new([slabSize]T))
	}

	s.data.nextSlot++

	return slot
}

func (s *Store[T]) setSparse(idx, slot uint32) {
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

func (s *Store[T]) setPresenceBit(idx uint32) {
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
// no-op. Returns ErrEntityNotFound if eid is dead.
func (s *Store[T]) Remove(eid EntityID) error {
	if !s.ws.alive(eid) {
		return eris.Wrapf(ErrEntityNotFound, "entity %v", eid)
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
func (s *Store[T]) removeUnchecked(idx uint32) {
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
func (s *Store[T]) All() iter.Seq2[EntityID, *T] {
	return func(yield func(EntityID, *T) bool) {
		s.Iter(yield)
	}
}

// Iter invokes yield for every live entity holding this component in deterministic ascending
// EntityID index order. Separated from All so callers ranging over All inline the wrapper closure
// with zero heap allocations.
func (s *Store[T]) Iter(yield func(EntityID, *T) bool) {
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

func (s *Store[T]) iterFast(
	base uint32, mask uint64, startVersion, startReset uint64,
	yield func(EntityID, *T) bool,
) (uint64, bool) {
	ws := s.ws

	for mask != 0 {
		bit := uint32(bits.TrailingZeros64(mask)) //nolint:gosec // 0..63
		mask &= mask - 1
		idx := base + bit
		eid := newEntityID(idx, ws.entities[idx].generation)

		if !yield(eid, s.SlotPtrUnchecked(idx)) {
			return 0, true
		}

		if s.data.version != startVersion || ws.resetEpoch != startReset {
			break
		}
	}

	return mask, false
}

func (s *Store[T]) iterSlow(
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
		if !yield(eid, s.SlotPtrUnchecked(idx)) {
			return false
		}
	}

	return true
}

func (s *Store[T]) stillMatchesAtEpoch(idx uint32, startEpoch uint64) bool {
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
func (s *Store[T]) Single() (EntityID, *T, error) {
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

		return eid, s.SlotPtrUnchecked(idx), nil
	}

	assert.That(false, "store count was 1 but presence bitset was empty")

	return 0, nil, ErrSingleNoResult
}

func (s *Store[T]) encodeIndex(idx uint32) ([]byte, error) {
	ptr := s.SlotPtrUnchecked(idx)

	data, err := schema.Serialize(*ptr)
	if err != nil {
		return nil, eris.Wrapf(err, "failed to serialize component %q", s.name)
	}

	return data, nil
}

func (s *Store[T]) decodeIndex(idx uint32, data []byte) error {
	var val T
	if err := schema.Deserialize(data, &val); err != nil {
		return eris.Wrapf(err, "failed to deserialize component %q", s.name)
	}

	s.setUnchecked(idx, val)

	return nil
}

func (s *Store[T]) resetData() {
	nextVersion := s.data.version + 1
	s.data = storeData[T]{version: nextVersion}
}

func (s *Store[T]) swapData(other abstractStore) {
	otherStore, ok := other.(*Store[T])
	assert.That(ok, "swapData store type mismatch")

	nextVersion := s.data.version + 1
	s.data = otherStore.data
	s.data.version = nextVersion
}

func (s *Store[T]) newEmpty(ws *worldState) abstractStore {
	return newStore[T](ws, s.cid, s.name)
}

func (s *Store[T]) checkAliasesInto(tr *aliasTracker) error {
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
				ptr := s.SlotPtrUnchecked(idx)

				if err := tr.scanValue(reflect.ValueOf(ptr).Elem(), eid, s.name, ""); err != nil {
					return err
				}
			}
		}
	}

	return nil
}

func (s *Store[T]) checkInvariants(expectedEntities map[uint32]struct{}) error {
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

	if int(s.data.nextSlot) != s.data.count+len(s.data.freeSlots)+s.data.quarantine.len() {
		return eris.Errorf("store %s: nextSlot=%d != count(%d) + free(%d) + quarantine(%d)",
			s.name, s.data.nextSlot, s.data.count, len(s.data.freeSlots), s.data.quarantine.len())
	}

	if err := s.checkBitsetSummaryInvariants(); err != nil {
		return err
	}

	return s.checkSparseAndPresenceInvariants(expectedEntities, freeSeen)
}

func (s *Store[T]) checkBitsetSummaryInvariants() error {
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

func (s *Store[T]) checkSparseAndPresenceInvariants(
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

func (s *Store[T]) checkPresenceBit(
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

	if prevIdx, dup := usedSlots[slot]; dup {
		return eris.Errorf("store %s: entity indices %d and %d share slot %d", s.name, prevIdx, idx, slot)
	}

	usedSlots[slot] = idx

	return nil
}

func (s *Store[T]) checkSparsePages() error {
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
