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

// entitySet is a set of entity IDs whose iteration costs its size, not its capacity.
type entitySet struct {
	in   bitset
	list []EntityID
}

func (s *entitySet) add(n EntityID) {
	if !s.in.has(int(n)) {
		s.in.put(int(n), true)
		s.list = append(s.list, n)
	}
}

func (s *entitySet) take() []EntityID {
	out := s.list
	for _, n := range out {
		s.in.put(int(n), false)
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
