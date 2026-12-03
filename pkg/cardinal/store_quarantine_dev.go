//go:build !release

package cardinal

import (
	"fmt"
	"reflect"
)

// quarantineRingSize delays slab slot reuse outside release builds so a stale *T pointer from a
// removed component or destroyed entity cannot immediately alias a newly created entity.
// Half a slab (32 slots) fits inside the already-allocated first [64]T slab, keeping steady-state
// Add/Remove and Create/Destroy at 0 heap allocations.
const quarantineRingSize = slabSize / 2

type storeQuarantine struct {
	ring      [quarantineRingSize]uint32
	head      int
	count     int
	tickFreed []uint32
}

func (q *storeQuarantine) len() int {
	return q.count + len(q.tickFreed)
}

func (q *storeQuarantine) forEach(fn func(slot uint32)) {
	for i := range q.count {
		fn(q.ring[(q.head+i)%quarantineRingSize])
	}

	for _, slot := range q.tickFreed {
		fn(slot)
	}
}

func (s *componentStore[T]) quarantineSlot(slot uint32) {
	if s.ws.inTick {
		s.data.quarantine.tickFreed = append(s.data.quarantine.tickFreed, slot)
		return
	}

	s.pushRingSlot(slot)
}

func (s *componentStore[T]) pushRingSlot(slot uint32) {
	q := &s.data.quarantine
	if q.count == quarantineRingSize {
		oldest := q.ring[q.head]
		q.head = (q.head + 1) % quarantineRingSize
		q.count--

		s.data.freeSlots = append(s.data.freeSlots, oldest)
	}

	q.ring[(q.head+q.count)%quarantineRingSize] = slot
	q.count++
}

// flushTickQuarantine verifies that no quarantined slab slot was mutated through a stale *T
// pointer after removal or entity destruction, then releases slots freed during the tick into the
// FIFO quarantine ring.
func (s *componentStore[T]) flushTickQuarantine() {
	q := &s.data.quarantine

	for i := range q.count {
		slot := q.ring[(q.head+i)%quarantineRingSize]
		s.assertSlotStillZero(slot)
	}

	for _, slot := range q.tickFreed {
		s.assertSlotStillZero(slot)
		s.pushRingSlot(slot)
	}

	q.tickFreed = q.tickFreed[:0]
}

func (s *componentStore[T]) assertSlotStillZero(slot uint32) {
	ptr := &s.data.slabs[slot>>slabShift][slot&slabMask]
	if !reflect.ValueOf(ptr).Elem().IsZero() {
		panic(fmt.Sprintf(
			"cardinal: stale *%s pointer was mutated after component removal or entity destruction",
			s.name,
		))
	}
}
