//go:build release

package cardinal

// storeQuarantine holds the slots freed during the current tick until endTick in release builds,
// as dev builds do, so a write through a stale *T later in the same tick cannot land in another
// entity's component. Release builds skip the dev ring and the stale-write check: slots freed
// outside a tick, and slots flushed at endTick, recycle immediately via LIFO freeSlots.
type storeQuarantine struct {
	tickFreed []uint32
}

func (q *storeQuarantine) len() int { return len(q.tickFreed) }

func (q *storeQuarantine) forEach(fn func(slot uint32)) {
	for _, slot := range q.tickFreed {
		fn(slot)
	}
}

func (s *componentStore[T]) quarantineSlot(slot uint32) {
	if s.ws.inTick {
		s.data.quarantine.tickFreed = append(s.data.quarantine.tickFreed, slot)
		return
	}

	s.data.freeSlots = append(s.data.freeSlots, slot)
}

func (s *componentStore[T]) flushTickQuarantine() {
	q := &s.data.quarantine
	if len(q.tickFreed) == 0 {
		return
	}

	s.data.freeSlots = append(s.data.freeSlots, q.tickFreed...)
	q.tickFreed = q.tickFreed[:0]
}
