package cardinal

import "math/bits"

// sameWorldStores reports whether two stores are non-nil and belong to the same world.
func sameWorldStores(a, b anyComponentStore) bool {
	return a != nil && b != nil && a.ownerState() == b.ownerState()
}

// pushBitWord stores bw into stack while it fits, spilling into a pooled slice only beyond
// stackWordBufSize words. Keeping stack as a separate pointer that is only copied by value prevents
// Go's escape analysis from tainting stack when pooled.words escapes to [sync.Pool].
func pushBitWord(
	ws *ecsState,
	stack *[stackWordBufSize]bitWord,
	n int,
	pooled *wordSnapshotBuf,
	bw bitWord,
) (int, *wordSnapshotBuf) {
	if pooled == nil {
		if n < stackWordBufSize {
			stack[n] = bw
			return n + 1, nil
		}

		pooled = ws.getWordBuf()
		pooled.words = append(pooled.words[:0], stack[:]...)
	}

	pooled.words = append(pooled.words, bw)

	return len(pooled.words), pooled
}

// get2 returns pointers to A and B for live entity eid with a single liveness check.
func get2[A, B any](a *componentStore[A], b *componentStore[B], eid EntityID) (*A, *B, bool) {
	if !a.ws.alive(eid) {
		return nil, nil, false
	}

	idx := eid.index()

	slotA, ok := a.slotOf(idx)
	if !ok {
		return nil, nil, false
	}

	slotB, ok := b.slotOf(idx)
	if !ok {
		return nil, nil, false
	}

	return &a.data.slabs[slotA>>slabShift][slotA&slabMask],
		&b.data.slabs[slotB>>slabShift][slotB&slabMask],
		true
}

// get3 returns pointers to A, B, and C for live entity eid with a single liveness check.
func get3[A, B, C any](
	a *componentStore[A], b *componentStore[B], c *componentStore[C], eid EntityID,
) (*A, *B, *C, bool) {
	if !a.ws.alive(eid) {
		return nil, nil, nil, false
	}

	idx := eid.index()

	slotA, ok := a.slotOf(idx)
	if !ok {
		return nil, nil, nil, false
	}

	slotB, ok := b.slotOf(idx)
	if !ok {
		return nil, nil, nil, false
	}

	slotC, ok := c.slotOf(idx)
	if !ok {
		return nil, nil, nil, false
	}

	return &a.data.slabs[slotA>>slabShift][slotA&slabMask],
		&b.data.slabs[slotB>>slabShift][slotB&slabMask],
		&c.data.slabs[slotC>>slabShift][slotC&slabMask],
		true
}

// get4 returns pointers to A, B, C, and D for live entity eid with a single liveness check.
func get4[A, B, C, D any](
	a *componentStore[A], b *componentStore[B], c *componentStore[C], d *componentStore[D], eid EntityID,
) (*A, *B, *C, *D, bool) {
	if !a.ws.alive(eid) {
		return nil, nil, nil, nil, false
	}

	idx := eid.index()

	slotA, ok := a.slotOf(idx)
	if !ok {
		return nil, nil, nil, nil, false
	}

	slotB, ok := b.slotOf(idx)
	if !ok {
		return nil, nil, nil, nil, false
	}

	slotC, ok := c.slotOf(idx)
	if !ok {
		return nil, nil, nil, nil, false
	}

	slotD, ok := d.slotOf(idx)
	if !ok {
		return nil, nil, nil, nil, false
	}

	return &a.data.slabs[slotA>>slabShift][slotA&slabMask],
		&b.data.slabs[slotB>>slabShift][slotB&slabMask],
		&c.data.slabs[slotC>>slabShift][slotC&slabMask],
		&d.data.slabs[slotD>>slabShift][slotD&slabMask],
		true
}

// count2 returns the number of live entities holding both A and B.
func count2[A, B any](a *componentStore[A], b *componentStore[B]) int {
	minSum := min(len(a.data.summary), len(b.data.summary))
	total := 0

	for g := range minSum {
		sumWord := a.data.summary[g] & b.data.summary[g]
		for sumWord != 0 {
			wBit := bits.TrailingZeros64(sumWord)
			sumWord &= sumWord - 1
			w := g*slabSize + wBit
			total += bits.OnesCount64(a.data.bits[w] & b.data.bits[w])
		}
	}

	return total
}

// count3 returns the number of live entities holding A, B, and C.
func count3[A, B, C any](a *componentStore[A], b *componentStore[B], c *componentStore[C]) int {
	minSum := min(len(a.data.summary), len(b.data.summary), len(c.data.summary))
	total := 0

	for g := range minSum {
		sumWord := a.data.summary[g] & b.data.summary[g] & c.data.summary[g]
		for sumWord != 0 {
			wBit := bits.TrailingZeros64(sumWord)
			sumWord &= sumWord - 1
			w := g*slabSize + wBit
			total += bits.OnesCount64(a.data.bits[w] & b.data.bits[w] & c.data.bits[w])
		}
	}

	return total
}

// count4 returns the number of live entities holding A, B, C, and D.
func count4[A, B, C, D any](
	a *componentStore[A], b *componentStore[B], c *componentStore[C], d *componentStore[D],
) int {
	minSum := min(len(a.data.summary), len(b.data.summary), len(c.data.summary), len(d.data.summary))
	total := 0

	for g := range minSum {
		sumWord := a.data.summary[g] & b.data.summary[g] & c.data.summary[g] & d.data.summary[g]
		for sumWord != 0 {
			wBit := bits.TrailingZeros64(sumWord)
			sumWord &= sumWord - 1
			w := g*slabSize + wBit
			total += bits.OnesCount64(a.data.bits[w] & b.data.bits[w] & c.data.bits[w] & d.data.bits[w])
		}
	}

	return total
}

// single2 returns the sole entity holding both A and B, or ErrSingleNoResult /
// ErrSingleMultipleResult.
func single2[A, B any](a *componentStore[A], b *componentStore[B]) (EntityID, *A, *B, error) {
	var (
		found    bool
		foundIdx uint32
	)

	minSum := min(len(a.data.summary), len(b.data.summary))

	for g := range minSum {
		sumWord := a.data.summary[g] & b.data.summary[g]
		for sumWord != 0 {
			wBit := bits.TrailingZeros64(sumWord)
			sumWord &= sumWord - 1
			w := g*slabSize + wBit

			mask := a.data.bits[w] & b.data.bits[w]
			if mask == 0 {
				continue
			}

			if found || bits.OnesCount64(mask) > 1 {
				return 0, nil, nil, ErrSingleMultipleResult
			}

			found = true
			bit := uint32(bits.TrailingZeros64(mask)) //nolint:gosec // 0..63
			foundIdx = uint32(w)*slabSize + bit       //nolint:gosec // bounded by maxEntityIndex
		}
	}

	if !found {
		return 0, nil, nil, ErrSingleNoResult
	}

	eid := newEntityID(foundIdx, a.ws.entities[foundIdx].generation)

	return eid, a.slotPtrUnchecked(foundIdx), b.slotPtrUnchecked(foundIdx), nil
}

// single3 returns the sole entity holding A, B, and C, or ErrSingleNoResult /
// ErrSingleMultipleResult.
func single3[A, B, C any](
	a *componentStore[A], b *componentStore[B], c *componentStore[C],
) (EntityID, *A, *B, *C, error) {
	var (
		found    bool
		foundIdx uint32
	)

	minSum := min(len(a.data.summary), len(b.data.summary), len(c.data.summary))

	for g := range minSum {
		sumWord := a.data.summary[g] & b.data.summary[g] & c.data.summary[g]
		for sumWord != 0 {
			wBit := bits.TrailingZeros64(sumWord)
			sumWord &= sumWord - 1
			w := g*slabSize + wBit

			mask := a.data.bits[w] & b.data.bits[w] & c.data.bits[w]
			if mask == 0 {
				continue
			}

			if found || bits.OnesCount64(mask) > 1 {
				return 0, nil, nil, nil, ErrSingleMultipleResult
			}

			found = true
			bit := uint32(bits.TrailingZeros64(mask)) //nolint:gosec // 0..63
			foundIdx = uint32(w)*slabSize + bit       //nolint:gosec // bounded by maxEntityIndex
		}
	}

	if !found {
		return 0, nil, nil, nil, ErrSingleNoResult
	}

	eid := newEntityID(foundIdx, a.ws.entities[foundIdx].generation)

	return eid, a.slotPtrUnchecked(foundIdx), b.slotPtrUnchecked(foundIdx), c.slotPtrUnchecked(foundIdx), nil
}

// single4 returns the sole entity holding A, B, C, and D, or ErrSingleNoResult /
// ErrSingleMultipleResult.
func single4[A, B, C, D any](
	a *componentStore[A], b *componentStore[B], c *componentStore[C], d *componentStore[D],
) (EntityID, *A, *B, *C, *D, error) {
	var (
		found    bool
		foundIdx uint32
	)

	minSum := min(len(a.data.summary), len(b.data.summary), len(c.data.summary), len(d.data.summary))

	for g := range minSum {
		sumWord := a.data.summary[g] & b.data.summary[g] & c.data.summary[g] & d.data.summary[g]
		for sumWord != 0 {
			wBit := bits.TrailingZeros64(sumWord)
			sumWord &= sumWord - 1
			w := g*slabSize + wBit

			mask := a.data.bits[w] & b.data.bits[w] & c.data.bits[w] & d.data.bits[w]
			if mask == 0 {
				continue
			}

			if found || bits.OnesCount64(mask) > 1 {
				return 0, nil, nil, nil, nil, ErrSingleMultipleResult
			}

			found = true
			bit := uint32(bits.TrailingZeros64(mask)) //nolint:gosec // 0..63
			foundIdx = uint32(w)*slabSize + bit       //nolint:gosec // bounded by maxEntityIndex
		}
	}

	if !found {
		return 0, nil, nil, nil, nil, ErrSingleNoResult
	}

	eid := newEntityID(foundIdx, a.ws.entities[foundIdx].generation)

	return eid,
		a.slotPtrUnchecked(foundIdx),
		b.slotPtrUnchecked(foundIdx),
		c.slotPtrUnchecked(foundIdx),
		d.slotPtrUnchecked(foundIdx),
		nil
}

func snapshotWords2[A, B any](
	a *componentStore[A], b *componentStore[B], stack *[stackWordBufSize]bitWord,
) (int, *wordSnapshotBuf) {
	ws := a.ws
	n := 0

	var pooled *wordSnapshotBuf

	minSum := min(len(a.data.summary), len(b.data.summary))

	for g := range minSum {
		sumWord := a.data.summary[g] & b.data.summary[g]
		for sumWord != 0 {
			wBit := bits.TrailingZeros64(sumWord)
			sumWord &= sumWord - 1
			w := g*slabSize + wBit

			if mask := a.data.bits[w] & b.data.bits[w]; mask != 0 {
				n, pooled = pushBitWord(ws, stack, n, pooled, bitWord{
					wordIdx: uint32(w), //nolint:gosec // bounded by maxEntityIndex
					mask:    mask,
				})
			}
		}
	}

	return n, pooled
}

func snapshotWords3[A, B, C any](
	a *componentStore[A], b *componentStore[B], c *componentStore[C], stack *[stackWordBufSize]bitWord,
) (int, *wordSnapshotBuf) {
	ws := a.ws
	n := 0

	var pooled *wordSnapshotBuf

	minSum := min(len(a.data.summary), len(b.data.summary), len(c.data.summary))

	for g := range minSum {
		sumWord := a.data.summary[g] & b.data.summary[g] & c.data.summary[g]
		for sumWord != 0 {
			wBit := bits.TrailingZeros64(sumWord)
			sumWord &= sumWord - 1
			w := g*slabSize + wBit

			if mask := a.data.bits[w] & b.data.bits[w] & c.data.bits[w]; mask != 0 {
				n, pooled = pushBitWord(ws, stack, n, pooled, bitWord{
					wordIdx: uint32(w), //nolint:gosec // bounded by maxEntityIndex
					mask:    mask,
				})
			}
		}
	}

	return n, pooled
}

func snapshotWords4[A, B, C, D any](
	a *componentStore[A],
	b *componentStore[B],
	c *componentStore[C],
	d *componentStore[D],
	stack *[stackWordBufSize]bitWord,
) (int, *wordSnapshotBuf) {
	ws := a.ws
	n := 0

	var pooled *wordSnapshotBuf

	minSum := min(len(a.data.summary), len(b.data.summary), len(c.data.summary), len(d.data.summary))

	for g := range minSum {
		sumWord := a.data.summary[g] & b.data.summary[g] & c.data.summary[g] & d.data.summary[g]
		for sumWord != 0 {
			wBit := bits.TrailingZeros64(sumWord)
			sumWord &= sumWord - 1
			w := g*slabSize + wBit

			if mask := a.data.bits[w] & b.data.bits[w] & c.data.bits[w] & d.data.bits[w]; mask != 0 {
				n, pooled = pushBitWord(ws, stack, n, pooled, bitWord{
					wordIdx: uint32(w), //nolint:gosec // bounded by maxEntityIndex
					mask:    mask,
				})
			}
		}
	}

	return n, pooled
}

// iter2 yields every live entity holding both A and B in ascending entity-index order, with zero
// interface dispatch and zero heap allocations up to 1,024 entities.
func iter2[A, B any](a *componentStore[A], b *componentStore[B], yield func(EntityID, *A, *B) bool) {
	if a.data.count == 0 || b.data.count == 0 {
		return
	}

	ws := a.ws
	vA, vB := a.data.version, b.data.version
	startReset := ws.resetEpoch
	startEpoch := ws.epoch

	var stack [stackWordBufSize]bitWord

	n, pooled := snapshotWords2(a, b, &stack)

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

		if a.data.version == vA && b.data.version == vB && ws.resetEpoch == startReset {
			var stopped bool

			mask, stopped = iter2Fast(ws, a, b, base, mask, vA, vB, startReset, yield)
			if stopped {
				return
			}

			if mask == 0 {
				continue
			}
		}

		if !iter2Slow(ws, a, b, base, mask, startReset, startEpoch, yield) {
			return
		}
	}
}

func iter2Fast[A, B any](
	ws *ecsState, a *componentStore[A], b *componentStore[B],
	base uint32, mask uint64, vA, vB, startReset uint64,
	yield func(EntityID, *A, *B) bool,
) (uint64, bool) {
	for mask != 0 {
		bit := uint32(bits.TrailingZeros64(mask)) //nolint:gosec // 0..63
		mask &= mask - 1
		idx := base + bit
		eid := newEntityID(idx, ws.entities[idx].generation)

		if !yield(eid, a.slotPtrUnchecked(idx), b.slotPtrUnchecked(idx)) {
			return 0, true
		}

		if a.data.version != vA || b.data.version != vB || ws.resetEpoch != startReset {
			break
		}
	}

	return mask, false
}

func iter2Slow[A, B any](
	ws *ecsState, a *componentStore[A], b *componentStore[B],
	base uint32, mask uint64, startReset, startEpoch uint64,
	yield func(EntityID, *A, *B) bool,
) bool {
	for mask != 0 {
		if ws.resetEpoch != startReset {
			return false
		}

		bit := uint32(bits.TrailingZeros64(mask)) //nolint:gosec // 0..63
		mask &= mask - 1
		idx := base + bit

		if !a.stillMatchesAtEpoch(idx, startEpoch) || !b.hasIndex(idx) {
			continue
		}

		eid := newEntityID(idx, ws.entities[idx].generation)
		if !yield(eid, a.slotPtrUnchecked(idx), b.slotPtrUnchecked(idx)) {
			return false
		}
	}

	return true
}

// iter3 yields every live entity holding A, B, and C in ascending entity-index order, with zero
// interface dispatch and zero heap allocations up to 1,024 entities.
func iter3[A, B, C any](
	a *componentStore[A], b *componentStore[B], c *componentStore[C], yield func(EntityID, *A, *B, *C) bool,
) {
	if a.data.count == 0 || b.data.count == 0 || c.data.count == 0 {
		return
	}

	ws := a.ws
	vA, vB, vC := a.data.version, b.data.version, c.data.version
	startReset := ws.resetEpoch
	startEpoch := ws.epoch

	var stack [stackWordBufSize]bitWord

	n, pooled := snapshotWords3(a, b, c, &stack)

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

		if a.data.version == vA && b.data.version == vB && c.data.version == vC && ws.resetEpoch == startReset {
			var stopped bool

			mask, stopped = iter3Fast(ws, a, b, c, base, mask, vA, vB, vC, startReset, yield)
			if stopped {
				return
			}

			if mask == 0 {
				continue
			}
		}

		if !iter3Slow(ws, a, b, c, base, mask, startReset, startEpoch, yield) {
			return
		}
	}
}

func iter3Fast[A, B, C any](
	ws *ecsState, a *componentStore[A], b *componentStore[B], c *componentStore[C],
	base uint32, mask uint64, vA, vB, vC, startReset uint64,
	yield func(EntityID, *A, *B, *C) bool,
) (uint64, bool) {
	for mask != 0 {
		bit := uint32(bits.TrailingZeros64(mask)) //nolint:gosec // 0..63
		mask &= mask - 1
		idx := base + bit
		eid := newEntityID(idx, ws.entities[idx].generation)

		if !yield(eid, a.slotPtrUnchecked(idx), b.slotPtrUnchecked(idx), c.slotPtrUnchecked(idx)) {
			return 0, true
		}

		if a.data.version != vA || b.data.version != vB || c.data.version != vC || ws.resetEpoch != startReset {
			break
		}
	}

	return mask, false
}

func iter3Slow[A, B, C any](
	ws *ecsState, a *componentStore[A], b *componentStore[B], c *componentStore[C],
	base uint32, mask uint64, startReset, startEpoch uint64,
	yield func(EntityID, *A, *B, *C) bool,
) bool {
	for mask != 0 {
		if ws.resetEpoch != startReset {
			return false
		}

		bit := uint32(bits.TrailingZeros64(mask)) //nolint:gosec // 0..63
		mask &= mask - 1
		idx := base + bit

		if !a.stillMatchesAtEpoch(idx, startEpoch) || !b.hasIndex(idx) || !c.hasIndex(idx) {
			continue
		}

		eid := newEntityID(idx, ws.entities[idx].generation)
		if !yield(eid, a.slotPtrUnchecked(idx), b.slotPtrUnchecked(idx), c.slotPtrUnchecked(idx)) {
			return false
		}
	}

	return true
}

// iter4 yields every live entity holding A, B, C, and D in ascending entity-index order, with zero
// interface dispatch and zero heap allocations up to 1,024 entities.
func iter4[A, B, C, D any](
	a *componentStore[A],
	b *componentStore[B],
	c *componentStore[C],
	d *componentStore[D],
	yield func(EntityID, *A, *B, *C, *D) bool,
) {
	if a.data.count == 0 || b.data.count == 0 || c.data.count == 0 || d.data.count == 0 {
		return
	}

	ws := a.ws
	vA, vB, vC, vD := a.data.version, b.data.version, c.data.version, d.data.version
	startReset := ws.resetEpoch
	startEpoch := ws.epoch

	var stack [stackWordBufSize]bitWord

	n, pooled := snapshotWords4(a, b, c, d, &stack)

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

		if a.data.version == vA && b.data.version == vB && c.data.version == vC &&
			d.data.version == vD && ws.resetEpoch == startReset {
			var stopped bool

			mask, stopped = iter4Fast(ws, a, b, c, d, base, mask, vA, vB, vC, vD, startReset, yield)
			if stopped {
				return
			}

			if mask == 0 {
				continue
			}
		}

		if !iter4Slow(ws, a, b, c, d, base, mask, startReset, startEpoch, yield) {
			return
		}
	}
}

func iter4Fast[A, B, C, D any](
	ws *ecsState, a *componentStore[A], b *componentStore[B], c *componentStore[C], d *componentStore[D],
	base uint32, mask uint64, vA, vB, vC, vD, startReset uint64,
	yield func(EntityID, *A, *B, *C, *D) bool,
) (uint64, bool) {
	for mask != 0 {
		bit := uint32(bits.TrailingZeros64(mask)) //nolint:gosec // 0..63
		mask &= mask - 1
		idx := base + bit
		eid := newEntityID(idx, ws.entities[idx].generation)

		if !yield(eid,
			a.slotPtrUnchecked(idx), b.slotPtrUnchecked(idx),
			c.slotPtrUnchecked(idx), d.slotPtrUnchecked(idx)) {
			return 0, true
		}

		if a.data.version != vA || b.data.version != vB || c.data.version != vC ||
			d.data.version != vD || ws.resetEpoch != startReset {
			break
		}
	}

	return mask, false
}

func iter4Slow[A, B, C, D any](
	ws *ecsState, a *componentStore[A], b *componentStore[B], c *componentStore[C], d *componentStore[D],
	base uint32, mask uint64, startReset, startEpoch uint64,
	yield func(EntityID, *A, *B, *C, *D) bool,
) bool {
	for mask != 0 {
		if ws.resetEpoch != startReset {
			return false
		}

		bit := uint32(bits.TrailingZeros64(mask)) //nolint:gosec // 0..63
		mask &= mask - 1
		idx := base + bit

		if !a.stillMatchesAtEpoch(idx, startEpoch) || !b.hasIndex(idx) ||
			!c.hasIndex(idx) || !d.hasIndex(idx) {
			continue
		}

		eid := newEntityID(idx, ws.entities[idx].generation)
		if !yield(eid,
			a.slotPtrUnchecked(idx), b.slotPtrUnchecked(idx),
			c.slotPtrUnchecked(idx), d.slotPtrUnchecked(idx)) {
			return false
		}
	}

	return true
}
