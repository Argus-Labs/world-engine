package cardinal

// bitset is a set of small integers. Missing words read as zero.
type bitset []uint64

func (b *bitset) word(w int) uint64 {
	if w < len(*b) {
		return (*b)[w]
	}

	return 0
}

func (b *bitset) has(i int) bool { return b.word(i>>6)&(1<<(i&63)) != 0 }

func (b *bitset) put(i int, on bool) {
	w := i >> 6
	if !on {
		if w < len(*b) {
			(*b)[w] &^= 1 << (i & 63)
		}

		return
	}

	for len(*b) <= w {
		*b = append(*b, 0)
	}

	(*b)[w] |= 1 << (i & 63)
}

func (b *bitset) or(o bitset) {
	for len(*b) < len(o) {
		*b = append(*b, 0)
	}

	for w, word := range o {
		(*b)[w] |= word
	}
}

// indexSet is a set of dense entity indices whose iteration costs its size, not its capacity.
type indexSet struct {
	in   bitset
	list []uint32
}

func (s *indexSet) add(idx uint32) {
	i := int(idx)
	if !s.in.has(i) {
		s.in.put(i, true)
		s.list = append(s.list, idx)
	}
}

func (s *indexSet) take() []uint32 {
	out := s.list
	for _, idx := range out {
		s.in.put(int(idx), false)
	}

	s.list = nil

	return out
}

// -------------------------------------------------------------------------------------------------
// Roster: each reader with a sync stream has a dense slot.
// -------------------------------------------------------------------------------------------------

type syncRoster struct {
	readers []syncReader // by slot
	slotOf  map[string]int
	live    bitset // slots whose stream is currently open
	free    []int
	cooling []int // left this tick; reusable once settle finishes
}

// syncReader is one slot. Only reconcile changes its stream fields, so a tick's commit and
// events see the stream that was open when the tick ran.
type syncReader struct {
	player     string // "" while the slot is free
	subscriber *streamSubscriber
	generation uint64 // the world_sync subscription the stream was opened for
	stream     uint64
	sequence   uint64
	clock      uint64 // the stream's server time so far: its Times added up, in Unix milliseconds
}

func (r *syncRoster) leave(player string) {
	if s, ok := r.slotOf[player]; ok {
		r.cooling = append(r.cooling, s)
	}
}

func (r *syncRoster) release() {
	for _, s := range r.cooling {
		delete(r.slotOf, r.readers[s].player)
		r.readers[s] = syncReader{}
		r.free = append(r.free, s)
	}

	r.cooling = r.cooling[:0]
}
