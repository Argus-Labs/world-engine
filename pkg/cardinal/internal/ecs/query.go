package ecs

import (
	"math/bits"
	"sync"

	"github.com/kelindar/bitmap"
	"github.com/rotisserie/eris"
)

// stackWordBufSize fits 16 bitset words = 1,024 entities on the stack with zero heap allocations
// and zero [sync.Pool] overhead for typical queries. Larger queries borrow from ws.wordPool.
const stackWordBufSize = 16

type bitWord struct {
	wordIdx uint32
	mask    uint64
}

type wordSnapshotBuf struct {
	words []bitWord
}

// QuerySpec describes a bitset query over component stores belonging to one world.
type QuerySpec struct {
	ws         *worldState
	include    []AnyStore
	exclude    []AnyStore
	exact      bool
	exactMask  uint64
	exactExtra bitmap.Bitmap
	hasExtra   bool
}

// NewQuerySpec validates that all stores are non-nil and belong to the same world, then constructs
// a QuerySpec. If include is empty and ws is nil, returns an error.
func NewQuerySpec(w *World, include, exclude []AnyStore, exact bool) (QuerySpec, error) {
	var ws *worldState
	if w != nil {
		ws = w.state
	}

	var (
		exactMask  uint64
		exactExtra bitmap.Bitmap
		hasExtra   bool
	)

	for _, s := range include {
		if s == nil {
			return QuerySpec{}, eris.New("query received a nil/zero component handle; register it on a World first")
		}

		sws := s.worldState()
		if ws == nil {
			ws = sws
		} else if ws != sws {
			return QuerySpec{}, eris.New("query component handles belong to different worlds")
		}

		cid := s.componentID()
		if cid < 64 {
			exactMask |= uint64(1) << cid
		} else {
			exactExtra.Set(cid)

			hasExtra = true
		}
	}

	for _, s := range exclude {
		if s == nil {
			return QuerySpec{}, eris.New("query exclude received a nil/zero component handle")
		}

		sws := s.worldState()
		if ws == nil {
			ws = sws
		} else if ws != sws {
			return QuerySpec{}, eris.New("query component handles belong to different worlds")
		}
	}

	if ws == nil {
		return QuerySpec{}, eris.New("query has no world or component handles")
	}

	return QuerySpec{
		ws:         ws,
		include:    include,
		exclude:    exclude,
		exact:      exact,
		exactMask:  exactMask,
		exactExtra: exactExtra,
		hasExtra:   hasExtra,
	}, nil
}

// matchesIndex reports whether live entity index idx satisfies q's include, exclude, and exact rules.
func (q *QuerySpec) matchesIndex(idx uint32) bool {
	if int(idx) >= len(q.ws.entities) || !q.ws.entities[idx].alive {
		return false
	}

	for _, s := range q.include {
		if !s.hasIndex(idx) {
			return false
		}
	}

	for _, s := range q.exclude {
		if s.hasIndex(idx) {
			return false
		}
	}

	if q.exact {
		return q.ws.entityHasExactMask(idx, q.exactMask, q.exactExtra, q.hasExtra)
	}

	return true
}

// MatchEntity reports whether live entity eid matches q, returning its entity index.
func (q *QuerySpec) MatchEntity(eid EntityID) (uint32, bool) {
	if !q.ws.alive(eid) {
		return 0, false
	}

	idx := eid.index()
	if !q.matchesIndex(idx) {
		return 0, false
	}

	return idx, true
}

// Count returns the number of live entities currently matching q without touching component slabs.
func (q *QuerySpec) Count() int {
	if len(q.include) == 0 {
		return q.countNoInclude()
	}

	minSum := len(q.include[0].presenceSummary())
	for _, s := range q.include[1:] {
		if l := len(s.presenceSummary()); l < minSum {
			minSum = l
		}
	}

	if minSum == 0 {
		return 0
	}

	total := 0

	for g := range minSum {
		sumWord := q.include[0].presenceSummary()[g]
		for _, s := range q.include[1:] {
			sumWord &= s.presenceSummary()[g]
		}

		for sumWord != 0 {
			wBit := bits.TrailingZeros64(sumWord)
			sumWord &= sumWord - 1
			wordIdx := g*slabSize + wBit

			if mask := q.wordMask(wordIdx); mask != 0 {
				total += bits.OnesCount64(mask)
			}
		}
	}

	return total
}

func (q *QuerySpec) countNoInclude() int {
	if len(q.exclude) == 0 && !q.exact {
		return len(q.ws.entities) - len(q.ws.free)
	}

	count := 0

	for idx := range q.ws.entities {
		if q.matchesIndex(uint32(idx)) {
			count++
		}
	}

	return count
}

// Single returns the sole matching entity and its index, or ErrSingleNoResult /
// ErrSingleMultipleResult.
func (q *QuerySpec) Single() (EntityID, uint32, error) {
	if len(q.include) == 0 {
		return q.singleAllEntities()
	}

	var (
		found    bool
		foundEID EntityID
		foundIdx uint32
	)

	minSum := minSummaryLen(q.include)

	for g := range minSum {
		sumWord := q.intersectSummary(g)
		for sumWord != 0 {
			wBit := bits.TrailingZeros64(sumWord)
			sumWord &= sumWord - 1
			wordIdx := g*slabSize + wBit

			mask := q.wordMask(wordIdx)
			if mask == 0 {
				continue
			}

			if found || bits.OnesCount64(mask) > 1 {
				return 0, 0, ErrSingleMultipleResult
			}

			bit := uint32(bits.TrailingZeros64(mask)) //nolint:gosec // 0..63
			idx := uint32(wordIdx)*slabSize + bit     //nolint:gosec // bounded by maxEntityIndex
			foundEID = newEntityID(idx, q.ws.entities[idx].generation)
			foundIdx = idx
			found = true
		}
	}

	if !found {
		return 0, 0, ErrSingleNoResult
	}

	return foundEID, foundIdx, nil
}

func (q *QuerySpec) singleAllEntities() (EntityID, uint32, error) {
	var (
		found    bool
		foundEID EntityID
		foundIdx uint32
	)

	for i, rec := range q.ws.entities {
		idx := uint32(i)
		if !rec.alive || !q.matchesIndex(idx) {
			continue
		}

		if found {
			return 0, 0, ErrSingleMultipleResult
		}

		found = true
		foundIdx = idx
		foundEID = newEntityID(idx, rec.generation)
	}

	if !found {
		return 0, 0, ErrSingleNoResult
	}

	return foundEID, foundIdx, nil
}

func minSummaryLen(stores []AnyStore) int {
	minLen := len(stores[0].presenceSummary())

	for _, s := range stores[1:] {
		if l := len(s.presenceSummary()); l < minLen {
			minLen = l
		}
	}

	return minLen
}

func (q *QuerySpec) intersectSummary(g int) uint64 {
	sumWord := q.include[0].presenceSummary()[g]

	for _, s := range q.include[1:] {
		sumWord &= s.presenceSummary()[g]
	}

	return sumWord
}

// Iter invokes yield(eid, idx) for each entity matching q in ascending EntityID index order.
// Safe across structural mutations (Create, Destroy, Set, Remove, Reset, Restore) during iteration.
func (q *QuerySpec) Iter(yield func(eid EntityID, idx uint32) bool) {
	ws := q.ws
	startVersion := ws.structVersion
	startReset := ws.resetEpoch
	startEpoch := ws.epoch

	var stack [stackWordBufSize]bitWord

	n, pooled := q.snapshotWords(&stack)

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

		if ws.structVersion == startVersion && ws.resetEpoch == startReset {
			var stopped bool

			mask, stopped = q.iterFast(base, mask, startVersion, startReset, yield)
			if stopped {
				return
			}

			if mask == 0 {
				continue
			}
		}

		if !q.iterSlow(base, mask, startReset, startEpoch, yield) {
			return
		}
	}
}

func (q *QuerySpec) iterFast(
	base uint32, mask uint64, startVersion, startReset uint64,
	yield func(eid EntityID, idx uint32) bool,
) (uint64, bool) {
	ws := q.ws

	for mask != 0 {
		bit := uint32(bits.TrailingZeros64(mask)) //nolint:gosec // 0..63
		mask &= mask - 1
		idx := base + bit
		eid := newEntityID(idx, ws.entities[idx].generation)

		if !yield(eid, idx) {
			return 0, true
		}

		if ws.structVersion != startVersion || ws.resetEpoch != startReset {
			break
		}
	}

	return mask, false
}

func (q *QuerySpec) iterSlow(
	base uint32, mask uint64, startReset, startEpoch uint64,
	yield func(eid EntityID, idx uint32) bool,
) bool {
	ws := q.ws

	for mask != 0 {
		if ws.resetEpoch != startReset {
			return false
		}

		bit := uint32(bits.TrailingZeros64(mask)) //nolint:gosec // 0..63
		mask &= mask - 1
		idx := base + bit

		if int(idx) >= len(ws.entities) {
			continue
		}

		rec := ws.entities[idx]
		if !rec.alive || rec.born > startEpoch || !q.matchesIndex(idx) {
			continue
		}

		if !yield(newEntityID(idx, rec.generation), idx) {
			return false
		}
	}

	return true
}

func (q *QuerySpec) wordMask(wordIdx int) uint64 {
	firstBits := q.include[0].presenceBits()
	if wordIdx >= len(firstBits) {
		return 0
	}

	mask := firstBits[wordIdx]

	for _, s := range q.include[1:] {
		b := s.presenceBits()
		if wordIdx >= len(b) {
			return 0
		}

		mask &= b[wordIdx]
		if mask == 0 {
			return 0
		}
	}

	for _, s := range q.exclude {
		b := s.presenceBits()
		if wordIdx < len(b) {
			mask &^= b[wordIdx]
			if mask == 0 {
				return 0
			}
		}
	}

	if q.exact && mask != 0 {
		base := uint32(wordIdx) << slabShift //nolint:gosec // bounded by maxEntityIndex
		filtered := uint64(0)

		for m := mask; m != 0; {
			bit := uint32(bits.TrailingZeros64(m)) //nolint:gosec // 0..63
			m &= m - 1

			if q.ws.entityHasExactMask(base+bit, q.exactMask, q.exactExtra, q.hasExtra) {
				filtered |= uint64(1) << bit
			}
		}

		return filtered
	}

	return mask
}

func (q *QuerySpec) snapshotWords(stack *[stackWordBufSize]bitWord) (int, *wordSnapshotBuf) {
	if len(q.include) == 0 {
		return q.snapshotAllEntities(stack)
	}

	ws := q.ws
	n := 0

	var pooled *wordSnapshotBuf

	minSum := minSummaryLen(q.include)

	for g := range minSum {
		sumWord := q.intersectSummary(g)
		for sumWord != 0 {
			wBit := bits.TrailingZeros64(sumWord)
			sumWord &= sumWord - 1
			wordIdx := g*slabSize + wBit

			if mask := q.wordMask(wordIdx); mask != 0 {
				n, pooled = pushBitWord(ws, stack, n, pooled, bitWord{
					wordIdx: uint32(wordIdx), //nolint:gosec // bounded by maxEntityIndex
					mask:    mask,
				})
			}
		}
	}

	return n, pooled
}

func (q *QuerySpec) snapshotAllEntities(stack *[stackWordBufSize]bitWord) (int, *wordSnapshotBuf) {
	ws := q.ws
	n := 0

	var pooled *wordSnapshotBuf

	numWords := (len(ws.entities) + slabSize - 1) / slabSize
	for w := range numWords {
		base := uint32(w) << slabShift
		limit := min(slabSize, len(ws.entities)-int(base))
		mask := uint64(0)

		for b := range limit {
			idx := base + uint32(b)
			if q.matchesIndex(idx) {
				mask |= uint64(1) << b
			}
		}

		if mask != 0 {
			n, pooled = pushBitWord(ws, stack, n, pooled, bitWord{
				wordIdx: uint32(w),
				mask:    mask,
			})
		}
	}

	return n, pooled
}

func snapshotSingleStoreWords[T any](s *Store[T], stack *[stackWordBufSize]bitWord) (int, *wordSnapshotBuf) {
	ws := s.ws
	n := 0

	var pooled *wordSnapshotBuf

	for g, sumWord := range s.data.summary {
		for sumWord != 0 {
			wBit := bits.TrailingZeros64(sumWord)
			sumWord &= sumWord - 1
			wordIdx := g*slabSize + wBit
			mask := s.data.bits[wordIdx]

			if mask == 0 {
				continue
			}

			n, pooled = pushBitWord(ws, stack, n, pooled, bitWord{
				wordIdx: uint32(wordIdx), //nolint:gosec // bounded by maxEntityIndex
				mask:    mask,
			})
		}
	}

	return n, pooled
}

func newWordPool() sync.Pool {
	return sync.Pool{
		New: func() any {
			return &wordSnapshotBuf{words: make([]bitWord, 0, 64)}
		},
	}
}
