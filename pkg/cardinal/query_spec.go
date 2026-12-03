package cardinal

import (
	"math/bits"
	"sync"

	"github.com/kelindar/bitmap"
	"github.com/rotisserie/eris"
)

// stackWordBufSize fits 16 bitset words = 1,024 entities on the stack with zero heap allocations
// and zero [sync.Pool] overhead for typical queries. Larger queries borrow from wordPool.
const stackWordBufSize = 16

type bitWord struct {
	wordIdx uint32
	mask    uint64
}

type wordSnapshotBuf struct {
	words []bitWord
}

// querySpec describes a bitset query over component stores belonging to one world. The query runs
// on includeBits and excludeBits; include and exclude keep the stores so the query can be refined.
type querySpec struct {
	ws          *ecsState
	include     []anyComponentStore
	exclude     []anyComponentStore
	includeBits []*storeBitset
	excludeBits []*storeBitset
	exact       bool
	exactMask   uint64
	exactExtra  bitmap.Bitmap
	hasExtra    bool
}

// newQuerySpec validates that all stores are non-nil and belong to the same world, then constructs
// a querySpec. If include is empty and ws is nil, returns an error.
func newQuerySpec(ws *ecsState, include, exclude []anyComponentStore, exact bool) (querySpec, error) {
	var (
		exactMask  uint64
		exactExtra bitmap.Bitmap
		hasExtra   bool
	)

	for _, s := range include {
		if s == nil {
			return querySpec{}, eris.New("query received a nil/zero component handle; register it on a World first")
		}

		sws := s.ownerState()
		if ws == nil {
			ws = sws
		} else if ws != sws {
			return querySpec{}, eris.New("query component handles belong to different worlds")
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
			return querySpec{}, eris.New("query exclude received a nil/zero component handle")
		}

		sws := s.ownerState()
		if ws == nil {
			ws = sws
		} else if ws != sws {
			return querySpec{}, eris.New("query component handles belong to different worlds")
		}
	}

	if ws == nil {
		return querySpec{}, eris.New("query has no world or component handles")
	}

	return querySpec{
		ws:          ws,
		include:     include,
		exclude:     exclude,
		includeBits: presences(include),
		excludeBits: presences(exclude),
		exact:       exact,
		exactMask:   exactMask,
		exactExtra:  exactExtra,
		hasExtra:    hasExtra,
	}, nil
}

func presences(stores []anyComponentStore) []*storeBitset {
	bits := make([]*storeBitset, len(stores))
	for i, s := range stores {
		bits[i] = s.presence()
	}

	return bits
}

// matchesIndex reports whether live entity index idx satisfies q's include, exclude, and exact rules.
func (q *querySpec) matchesIndex(idx uint32) bool {
	if int(idx) >= len(q.ws.entities) || !q.ws.entities[idx].alive {
		return false
	}

	for _, b := range q.includeBits {
		if !b.has(idx) {
			return false
		}
	}

	for _, b := range q.excludeBits {
		if b.has(idx) {
			return false
		}
	}

	if q.exact {
		return q.ws.entityHasExactMask(idx, q.exactMask, q.exactExtra, q.hasExtra)
	}

	return true
}

// MatchEntity reports whether live entity eid matches q, returning its entity index.
func (q *querySpec) MatchEntity(eid EntityID) (uint32, bool) {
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
func (q *querySpec) Count() int {
	if len(q.includeBits) == 0 {
		return q.countNoInclude()
	}

	minSum := q.minSummaryLen()
	total := 0

	for g := range minSum {
		sumWord := q.intersectSummary(g)
		for sumWord != 0 {
			wBit := bits.TrailingZeros64(sumWord)
			sumWord &= sumWord - 1
			total += bits.OnesCount64(q.wordMask(g*slabSize + wBit))
		}
	}

	return total
}

func (q *querySpec) countNoInclude() int {
	if len(q.excludeBits) == 0 && !q.exact {
		return len(q.ws.entities) - len(q.ws.free) - q.ws.retired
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
func (q *querySpec) Single() (EntityID, uint32, error) {
	if len(q.includeBits) == 0 {
		return q.singleAllEntities()
	}

	var (
		found    bool
		foundEID EntityID
		foundIdx uint32
	)

	minSum := q.minSummaryLen()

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

func (q *querySpec) singleAllEntities() (EntityID, uint32, error) {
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

func (q *querySpec) minSummaryLen() int {
	minLen := len(q.includeBits[0].summary)

	for _, b := range q.includeBits[1:] {
		minLen = min(minLen, len(b.summary))
	}

	return minLen
}

func (q *querySpec) intersectSummary(g int) uint64 {
	sumWord := q.includeBits[0].summary[g]

	for _, b := range q.includeBits[1:] {
		sumWord &= b.summary[g]
	}

	return sumWord
}

// matchVersion returns a counter that changes whenever an entity in an iteration snapshot could stop
// matching q.
//
// With include stores and no exact rule, a snapshot entity stops matching only by losing an include
// component or gaining an exclude component, and Destroy removes it from every include store first.
// Each store's version only grows between resets, so their sum changes whenever any of them does.
// Exact queries also depend on every other store, and queries without include stores on the entity
// table itself, so both use the world-wide counter.
func (q *querySpec) matchVersion() uint64 {
	if len(q.includeBits) == 0 || q.exact {
		return q.ws.structVersion
	}

	var v uint64
	for _, b := range q.includeBits {
		v += b.version
	}

	for _, b := range q.excludeBits {
		v += b.version
	}

	return v
}

// iterGuard tracks whether iteration may still take its fast path: no Reset or Restore, and no
// change that could make a snapshot entity stop matching. Changes to stores q does not name keep
// the fast path.
type iterGuard struct {
	q          *querySpec
	startReset uint64
	startMatch uint64
	seenStruct uint64
	stale      bool
}

func newIterGuard(q *querySpec) iterGuard {
	return iterGuard{
		q:          q,
		startReset: q.ws.resetEpoch,
		startMatch: q.matchVersion(),
		seenStruct: q.ws.structVersion,
	}
}

// recheck runs when the world-wide counter or the reset epoch moved since the last check.
func (g *iterGuard) recheck() bool {
	ws := g.q.ws
	g.seenStruct = ws.structVersion
	// Store versions only grow between resets, so once they differ they never match again.
	g.stale = ws.resetEpoch != g.startReset || g.q.matchVersion() != g.startMatch

	return !g.stale
}

// Iter invokes yield(eid, idx) for each entity matching q in ascending EntityID index order.
// Safe across structural mutations (Create, Destroy, Set, Remove, Reset, Restore) during iteration.
func (q *querySpec) Iter(yield func(eid EntityID, idx uint32) bool) {
	ws := q.ws
	guard := newIterGuard(q)
	startReset := ws.resetEpoch
	startEpoch := ws.epoch

	var stack [stackWordBufSize]bitWord

	n, pooled := q.snapshotWords(&stack)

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

		// The world-wide counter is checked first so an unmutated iteration pays one comparison.
		if !guard.stale &&
			(ws.structVersion == guard.seenStruct && ws.resetEpoch == guard.startReset || guard.recheck()) {
			var stopped bool

			mask, stopped = q.iterFast(base, mask, &guard, yield)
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

func (q *querySpec) iterFast(
	base uint32, mask uint64, guard *iterGuard, yield func(eid EntityID, idx uint32) bool,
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

		// Inline the cheap half of guard.fast: this runs once per yielded entity.
		if (ws.structVersion != guard.seenStruct || ws.resetEpoch != guard.startReset) && !guard.recheck() {
			break
		}
	}

	return mask, false
}

func (q *querySpec) iterSlow(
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

// wordMask returns the entities in presence word wordIdx that match q. wordIdx must be set in the
// include stores' summary intersection, so every include store has that word.
func (q *querySpec) wordMask(wordIdx int) uint64 {
	mask := ^uint64(0)
	for _, b := range q.includeBits {
		mask &= b.bits[wordIdx]
	}

	if len(q.excludeBits) == 0 && !q.exact {
		return mask
	}

	return q.filterMask(wordIdx, mask)
}

// filterMask removes the entities in word wordIdx of mask that q's exclude or exact rules reject.
func (q *querySpec) filterMask(wordIdx int, mask uint64) uint64 {
	for _, b := range q.excludeBits {
		if wordIdx < len(b.bits) {
			mask &^= b.bits[wordIdx]
		}
	}

	if !q.exact {
		return mask
	}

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

func (q *querySpec) snapshotWords(stack *[stackWordBufSize]bitWord) (int, *wordSnapshotBuf) {
	if len(q.includeBits) == 0 {
		return q.snapshotAllEntities(stack)
	}

	n := 0
	first, rest := q.includeBits[0].bits, q.includeBits[1:]
	filter := len(q.excludeBits) != 0 || q.exact

	var pooled *wordSnapshotBuf

	for g := range q.minSummaryLen() {
		sumWord := q.intersectSummary(g)
		for sumWord != 0 {
			wBit := bits.TrailingZeros64(sumWord)
			sumWord &= sumWord - 1
			wordIdx := g*slabSize + wBit

			mask := first[wordIdx]
			for _, b := range rest {
				mask &= b.bits[wordIdx]
			}

			if filter {
				mask = q.filterMask(wordIdx, mask)
			}

			if mask != 0 {
				n, pooled = pushBitWord(stack, n, pooled, bitWord{
					wordIdx: uint32(wordIdx), //nolint:gosec // bounded by maxEntityIndex
					mask:    mask,
				})
			}
		}
	}

	return n, pooled
}

func (q *querySpec) snapshotAllEntities(stack *[stackWordBufSize]bitWord) (int, *wordSnapshotBuf) {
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
			n, pooled = pushBitWord(stack, n, pooled, bitWord{
				wordIdx: uint32(w),
				mask:    mask,
			})
		}
	}

	return n, pooled
}

// pushBitWord stores bw into stack while it fits, spilling into a pooled slice only beyond
// stackWordBufSize words. Keeping stack as a separate pointer that is only copied by value prevents
// Go's escape analysis from tainting stack when pooled.words escapes to [sync.Pool].
func pushBitWord(
	stack *[stackWordBufSize]bitWord, n int, pooled *wordSnapshotBuf, bw bitWord,
) (int, *wordSnapshotBuf) {
	if pooled == nil {
		if n < stackWordBufSize {
			stack[n] = bw
			return n + 1, nil
		}

		pooled = getWordBuf()
		pooled.words = append(pooled.words[:0], stack[:]...)
	}

	pooled.words = append(pooled.words, bw)

	return len(pooled.words), pooled
}

// wordPool holds bitWord slices for queries exceeding stackWordBufSize. It is shared by all worlds
// so that a query's world pointer never escapes through it, which lets callers build query specs
// on the stack.
//
//nolint:gochecknoglobals // A process-wide cache; sharing it across worlds changes no behaviour.
var wordPool = sync.Pool{
	New: func() any {
		return &wordSnapshotBuf{words: make([]bitWord, 0, 64)}
	},
}

func getWordBuf() *wordSnapshotBuf {
	buf, _ := wordPool.Get().(*wordSnapshotBuf)
	buf.words = buf.words[:0]

	return buf
}

func putWordBuf(buf *wordSnapshotBuf) {
	buf.words = buf.words[:0]
	wordPool.Put(buf)
}
