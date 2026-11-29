//go:build release

package ecs

// storeQuarantine is empty in release builds so freed slots recycle immediately via LIFO freeSlots
// with zero memory or CPU overhead.
type storeQuarantine struct{}

func (*storeQuarantine) len() int             { return 0 }
func (*storeQuarantine) forEach(func(uint32)) {}

func (s *Store[T]) quarantineSlot(slot uint32) {
	s.data.freeSlots = append(s.data.freeSlots, slot)
}

func (s *Store[T]) flushTickQuarantine() {}
