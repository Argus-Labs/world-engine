package sync

import (
	"bytes"
	"slices"

	"github.com/argus-labs/world-engine/world"
)

// Row states of a SyncEvery table, by entity index.
const (
	// rowHeld: the row exists and its value has been put on the wire.
	rowHeld uint8 = 1 << iota
	// rowPending: the row changed since the value in last was sent.
	rowPending
)

// syncState is what the builder keeps for a table declared with SyncEvery(n), n > 1.
//
// For such a table the value clients hold is not the committed one: it is the last value put on
// the wire. The builder keeps that value, encoded, for every row. A flush compares against it,
// which is how a row that changed and changed back is skipped, and a baseline is written from it,
// which is how a session that joins between two flushes ends up holding exactly what every other
// session holds.
type syncState struct {
	every uint64
	// flags, gens and size are indexed by entity index.
	flags []uint8
	gens  []uint32
	// size is the length of the row's last value. A value of up to inlineMax bytes is kept in data,
	// at the row's index times stride, so that a flush, which compares every changed row with its
	// last value, walks one block of memory in order. A longer value is kept in long.
	size   []uint32
	data   []byte
	stride int
	long   [][]byte
	// pending lists the indexes marked rowPending, in the order they were marked. An index stays
	// listed after its flag is cleared; the flag decides.
	pending []uint32
}

const (
	// inlineMax is the longest encoded row a syncState keeps in its one block of memory.
	inlineMax = 64
	// maxRetainedLongBuf is the largest per-row long buffer kept across a shrink to <= inlineMax
	// so rows oscillating around inlineMax reuse their backing slice without reallocating, while
	// temporarily oversized buffers are still released.
	maxRetainedLongBuf = 4 << 10
)

func (s *syncState) clear() {
	clear(s.flags)
	clear(s.size)
	clear(s.long)
	s.pending = s.pending[:0]
}

func (s *syncState) grow(idx uint32) {
	if n := int(idx) + 1; n > len(s.flags) {
		s.flags = slices.Grow(s.flags, n-len(s.flags))[:n]
		s.gens = slices.Grow(s.gens, n-len(s.gens))[:n]
		s.size = slices.Grow(s.size, n-len(s.size))[:n]
		s.data = slices.Grow(s.data, n*s.stride-len(s.data))[:n*s.stride]
	}
}

// last returns the last value of the row at idx, which must be held.
func (s *syncState) last(idx uint32) []byte {
	n := int(s.size[idx])
	if n > inlineMax {
		return s.long[idx]
	}

	at := int(idx) * s.stride

	return s.data[at : at+n]
}

// keep stores value as the last value of the row at idx.
func (s *syncState) keep(idx uint32, value []byte) {
	n := len(value)
	s.size[idx] = uint32(n) //nolint:gosec // G115: a row is far shorter than 4 GiB

	if n > inlineMax {
		if len(s.long) < len(s.flags) {
			s.long = slices.Grow(s.long, len(s.flags)-len(s.long))[:len(s.flags)]
		}

		s.long[idx] = append(s.long[idx][:0], value...)

		return
	}

	if int(idx) < len(s.long) && cap(s.long[idx]) > maxRetainedLongBuf {
		s.long[idx] = nil
	}

	if n > s.stride {
		s.widen(n)
	}

	copy(s.data[int(idx)*s.stride:], value)
}

// widen makes room in data for values of n bytes.
func (s *syncState) widen(n int) {
	stride := (n + 7) &^ 7
	data := make([]byte, len(s.flags)*stride, cap(s.flags)*stride)

	for idx := range s.flags {
		copy(data[idx*stride:], s.data[idx*s.stride:(idx+1)*s.stride])
	}

	s.data, s.stride = data, stride
}

// holds reports whether e's row has a value on the wire.
func (s *syncState) holds(e world.Entity) bool {
	idx := e.Index()

	return int(idx) < len(s.flags) && s.flags[idx]&rowHeld != 0 && s.gens[idx] == e.Generation()
}

// sent records value as the value of e's row that is now on the wire.
func (s *syncState) sent(e world.Entity, value []byte) {
	idx := e.Index()
	s.grow(idx)
	s.flags[idx] = rowHeld
	s.gens[idx] = e.Generation()
	s.keep(idx, value)
}

// differs reports whether value is not what e's row was last sent as.
func (s *syncState) differs(e world.Entity, value []byte) bool {
	return !s.holds(e) || !bytes.Equal(s.last(e.Index()), value)
}

// settle clears e's pending mark: its row is as clients hold it.
func (s *syncState) settle(e world.Entity) {
	if s.holds(e) {
		s.flags[e.Index()] &^= rowPending
	}
}

// mark records that e's row changed and waits for the next flush. It reports false when the row
// has no value on the wire, so there is nothing for it to wait behind.
func (s *syncState) mark(e world.Entity) bool {
	if !s.holds(e) {
		return false
	}

	if idx := e.Index(); s.flags[idx]&rowPending == 0 {
		s.flags[idx] |= rowPending
		s.pending = append(s.pending, idx)
	}

	return true
}

// remove forgets e's row.
func (s *syncState) remove(e world.Entity) {
	if s.holds(e) {
		idx := e.Index()
		s.flags[idx] = 0
		s.size[idx] = 0

		if int(idx) < len(s.long) {
			s.long[idx] = nil
		}
	}
}

// value returns what e's row was last sent as.
func (s *syncState) value(e world.Entity) ([]byte, bool) {
	if !s.holds(e) {
		return nil, false
	}

	return s.last(e.Index()), true
}

// stageSync puts in the stage the rows of a SyncEvery table that travel this tick: inserts, on
// their own tick; on a flush tick, every row that changed since it was last sent and does not
// hold that value again; on any other tick, the urgent rows, under the same condition.
func (b *Builder) stageSync(t *table, ch *world.TableChange, tick world.TickNum) {
	st := t.sync

	for _, e := range ch.Deleted {
		st.remove(e)
	}

	for _, row := range ch.Inserted {
		dst := b.destination(t, row.Entity)
		dst.key(row.Entity)
		st.sent(row.Entity, dst.encode(tagTableRows, t.codec, row.Ptr))
	}

	if uint64(tick)%st.every != 0 {
		for _, row := range ch.Updated {
			// A row the builder does not know was edited outside a tick: it goes out like an insert.
			if !st.mark(row.Entity) {
				b.stageIfChanged(t, row)
			}
		}

		for _, e := range ch.Urgent {
			b.stageLatest(t, e)
		}

		return
	}

	for _, row := range ch.Updated {
		b.stageIfChanged(t, row)
	}

	for _, idx := range st.pending {
		if st.flags[idx]&rowPending != 0 {
			b.stageLatest(t, world.EntityFromSlot(idx, st.gens[idx]))
		}
	}

	st.pending = st.pending[:0]
}

// stageLatest stages e's committed row if it is not what clients hold.
func (b *Builder) stageLatest(t *table, e world.Entity) {
	if !t.sync.holds(e) {
		return
	}

	ptr, ok := t.view.Lookup(e)
	if !ok {
		t.sync.remove(e)
		return
	}

	b.stageIfChanged(t, world.Row{Entity: e, Ptr: ptr})
}

// stageIfChanged stages a row unless clients already hold its value.
func (b *Builder) stageIfChanged(t *table, row world.Row) {
	st := t.sync

	dst := b.destination(t, row.Entity)
	start := len(dst.rows)

	if value := dst.encode(tagTableRows, t.codec, row.Ptr); st.differs(row.Entity, value) {
		dst.key(row.Entity)
		st.sent(row.Entity, value)
	} else {
		dst.drop(start)
		st.settle(row.Entity)
	}
}
