package cardinal

import (
	"math/bits"
	"reflect"

	"github.com/rotisserie/eris"
)

// This file holds the structural invariant and alias checks for ecsState and componentStore.

func (ws *ecsState) checkNoAliases() error {
	tr := newAliasTracker()

	for _, store := range ws.stores {
		if err := store.checkAliasesInto(tr); err != nil {
			return err
		}
	}

	return tr.checkSlices()
}

// checkWorld checks structural ECS invariants that must always hold regardless of game logic.
func (ws *ecsState) checkWorld() error {
	if len(ws.stores) != int(ws.components.nextID) {
		return eris.Errorf("stores len %d != components nextID %d", len(ws.stores), ws.components.nextID)
	}

	expectedPerStore := make([]map[uint32]struct{}, len(ws.stores))
	for cid := range ws.stores {
		expectedPerStore[cid] = make(map[uint32]struct{})
	}

	liveCount, err := ws.checkEntitiesInvariants(expectedPerStore)
	if err != nil {
		return err
	}

	if err := ws.checkFreeHeapInvariants(liveCount); err != nil {
		return err
	}

	// Check every store's slabs, freelist, quarantine, sparse pages, and 2-level presence bitset.
	for cid, store := range ws.stores {
		if err := store.checkInvariants(expectedPerStore[cid]); err != nil {
			return err
		}
	}

	return nil
}

func (ws *ecsState) checkEntitiesInvariants(expectedPerStore []map[uint32]struct{}) (int, error) {
	liveCount := 0

	for index, rec := range ws.entities {
		if rec.generation == 0 {
			return 0, eris.Errorf("index %d has generation 0", index)
		}

		idx := uint32(index)

		if !rec.alive {
			if err := ws.checkDeadEntityInvariants(index, idx, rec); err != nil {
				return 0, err
			}

			continue
		}

		liveCount++

		if err := ws.collectEntityMask(index, idx, rec.mask, expectedPerStore); err != nil {
			return 0, err
		}

		if err := ws.checkExtraMaskInvariants(idx, expectedPerStore); err != nil {
			return 0, err
		}
	}

	return liveCount, nil
}

func (ws *ecsState) checkDeadEntityInvariants(index int, idx uint32, rec entityRecord) error {
	if rec.mask != 0 {
		return eris.Errorf("dead index %d has non-zero mask %x", index, rec.mask)
	}

	if ws.extraMasks != nil {
		if _, exists := ws.extraMasks[idx]; exists {
			return eris.Errorf("dead index %d still in extraMasks", index)
		}
	}

	return nil
}

func (ws *ecsState) collectEntityMask(
	index int, idx uint32, mask uint64, expectedPerStore []map[uint32]struct{},
) error {
	for m := mask; m != 0; {
		cid := bits.TrailingZeros64(m)
		m &= m - 1

		if cid >= len(ws.stores) {
			return eris.Errorf("entity %d mask bit %d out of range", index, cid)
		}

		expectedPerStore[cid][idx] = struct{}{}
	}

	return nil
}

func (ws *ecsState) checkExtraMaskInvariants(idx uint32, expectedPerStore []map[uint32]struct{}) error {
	if ws.extraMasks == nil {
		return nil
	}

	bm, exists := ws.extraMasks[idx]
	if !exists {
		return nil
	}

	if bm.Count() == 0 {
		return eris.Errorf("entity %d has empty extraMasks entry", idx)
	}

	var rangeErr error

	bm.Range(func(cid uint32) {
		if rangeErr != nil {
			return
		}

		if cid < 64 {
			rangeErr = eris.Errorf("extraMasks holds cid %d < 64", cid)
			return
		}

		if int(cid) >= len(ws.stores) {
			rangeErr = eris.Errorf("entity %d extraMask cid %d out of range", idx, cid)
			return
		}

		expectedPerStore[cid][idx] = struct{}{}
	})

	return rangeErr
}

func (ws *ecsState) checkFreeHeapInvariants(liveCount int) error {
	freeSeen := make(map[uint32]struct{}, len(ws.free))
	for i, index := range ws.free {
		if _, dup := freeSeen[index]; dup {
			return eris.Errorf("duplicate free index %d", index)
		}

		freeSeen[index] = struct{}{}

		if int(index) >= len(ws.entities) {
			return eris.Errorf("free index %d beyond entity table", index)
		}

		if ws.entities[index].alive {
			return eris.Errorf("index %d is both free and alive", index)
		}

		if ws.entities[index].generation == retiredGeneration {
			return eris.Errorf("retired index %d is free", index)
		}

		if i > 0 {
			parent := (i - 1) / 2
			if ws.free[parent] > index {
				return eris.Errorf("free min-heap violated at %d", i)
			}
		}
	}

	retired := 0

	for _, rec := range ws.entities {
		if !rec.alive && rec.generation == retiredGeneration {
			retired++
		}
	}

	if retired != ws.retired {
		return eris.Errorf("entity table has %d retired indices but the count is %d", retired, ws.retired)
	}

	if len(ws.entities) != liveCount+len(ws.free)+ws.retired {
		return eris.Errorf("entity table has %d entries but live=%d + free=%d + retired=%d",
			len(ws.entities), liveCount, len(ws.free), ws.retired)
	}

	return nil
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
