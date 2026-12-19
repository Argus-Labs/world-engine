package world

import "iter"

const (
	pageShift = 6
	pageSize  = 1 << pageShift
	pageMask  = pageSize - 1
)

type mapEntry[K comparable, V any] struct {
	key  K
	val  V
	dead bool
}

// Map is an unsynced, insertion-ordered map with paged storage (64 entries per page) and
// tombstone-until-commit compaction.
//
// Pointers returned by [Map.Mut] stay valid across inserts and deletes for the remainder of the
// tick (until commit compaction). [Map.Delete] tombstones the entry immediately so reads see it as
// absent while active [Map.All] loops continue undisturbed; tombstones compact in insertion order
// at tick commit, preserving deterministic iteration order.
type Map[K comparable, V any] struct {
	pages    []*[pageSize]mapEntry[K, V]
	len      int
	live     int
	index    map[K]int
	hasTombs bool
}

// NewMap creates an insertion-ordered paged [Map] and registers its commit-compaction hook on reg.
// Passing nil reg creates a standalone Map whose tombstones compact on explicit [Map.Compact].
func NewMap[K comparable, V any](reg *Registry) *Map[K, V] {
	m := &Map[K, V]{
		index: make(map[K]int),
	}
	if reg != nil {
		reg.OnCommit(m.Compact)
	}

	return m
}

// Len returns the number of live entries.
func (m *Map[K, V]) Len() int {
	return m.live
}

// Has reports whether k is present and live.
func (m *Map[K, V]) Has(k K) bool {
	idx, ok := m.index[k]
	return ok && !m.entry(idx).dead
}

// Get returns a copy of k's value and whether k is present.
func (m *Map[K, V]) Get(k K) (V, bool) {
	idx, ok := m.index[k]
	if !ok {
		var zero V
		return zero, false
	}

	e := m.entry(idx)
	if e.dead {
		var zero V
		return zero, false
	}

	return e.val, true
}

// Mut returns a pointer to k's stored value. The pointer stays valid across inserts and deletes
// until the end of the current tick (commit compaction).
func (m *Map[K, V]) Mut(k K) (*V, bool) {
	idx, ok := m.index[k]
	if !ok {
		return nil, false
	}

	e := m.entry(idx)
	if e.dead {
		return nil, false
	}

	return &e.val, true
}

// Set inserts or replaces k's value. Re-inserting a key deleted earlier in the same tick revives
// its slot in place or appends if already compacted.
func (m *Map[K, V]) Set(k K, v V) {
	if idx, ok := m.index[k]; ok {
		e := m.entry(idx)
		if e.dead {
			e.dead = false
			m.live++
		}

		e.val = v

		return
	}

	idx := m.len
	m.grow(idx)

	e := m.entry(idx)
	e.key = k
	e.val = v
	e.dead = false
	m.index[k] = idx
	m.len++
	m.live++
}

// Delete tombstones k immediately and reports whether k was present.
func (m *Map[K, V]) Delete(k K) bool {
	idx, ok := m.index[k]
	if !ok {
		return false
	}

	e := m.entry(idx)
	if e.dead {
		return false
	}

	e.dead = true

	var zero V

	e.val = zero
	m.live--
	m.hasTombs = true

	return true
}

// Clear removes all entries immediately.
func (m *Map[K, V]) Clear() {
	for i := range m.len {
		*m.entry(i) = mapEntry[K, V]{}
	}

	clear(m.index)
	m.len = 0
	m.live = 0
	m.hasTombs = false
}

// All iterates over all live entries in deterministic insertion order. Calling Set, Mut, or Delete
// during iteration is safe.
func (m *Map[K, V]) All() iter.Seq2[K, V] {
	return func(yield func(K, V) bool) {
		n := m.len
		for i := range n {
			e := m.entry(i)
			if e.dead {
				continue
			}

			if !yield(e.key, e.val) {
				return
			}
		}
	}
}

// Compact removes tombstoned slots in insertion order, preserving deterministic iteration order.
func (m *Map[K, V]) Compact() {
	if !m.hasTombs {
		return
	}

	write := 0

	for read := range m.len {
		src := m.entry(read)
		if src.dead {
			delete(m.index, src.key)
			continue
		}

		if write != read {
			dst := m.entry(write)
			*dst = *src
			m.index[dst.key] = write
		}

		write++
	}

	for i := write; i < m.len; i++ {
		*m.entry(i) = mapEntry[K, V]{}
	}

	m.len = write
	m.hasTombs = false
}

func (m *Map[K, V]) entry(idx int) *mapEntry[K, V] {
	return &m.pages[idx>>pageShift][idx&pageMask]
}

func (m *Map[K, V]) grow(idx int) {
	page := idx >> pageShift
	for len(m.pages) <= page {
		m.pages = append(m.pages, new([pageSize]mapEntry[K, V]))
	}
}
