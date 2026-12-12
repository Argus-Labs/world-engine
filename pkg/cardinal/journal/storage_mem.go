package journal

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"sync"
)

// MemStorage is a [Storage] that keeps everything in memory, for tests. It models what a crash
// loses: bytes appended to a segment are volatile until the segment is synced, and
// [MemStorage.Crash] returns the storage a restarted process would find.
type MemStorage struct {
	mu    sync.Mutex
	segs  map[uint64]*memSegment
	snaps map[uint64][]byte
}

type memSegment struct {
	data []byte
	// synced is how many bytes of data a crash keeps.
	synced int
	// durable is set by the segment's first sync: a segment that was never synced does not survive
	// a crash at all.
	durable bool
}

var _ Storage = (*MemStorage)(nil)

// NewMemStorage returns an empty in-memory storage.
func NewMemStorage() *MemStorage {
	return &MemStorage{segs: make(map[uint64]*memSegment), snaps: make(map[uint64][]byte)}
}

// Segments implements [Storage].
func (m *MemStorage) Segments(context.Context) ([]uint64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	return slices.Sorted(maps.Keys(m.segs)), nil
}

// ReadSegment implements [Storage].
func (m *MemStorage) ReadSegment(_ context.Context, id uint64) ([]byte, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	seg, ok := m.segs[id]
	if !ok {
		return nil, fmt.Errorf("%w: segment %d", ErrNotFound, id)
	}

	return slices.Clone(seg.data), nil
}

// AppendSegment implements [Storage].
func (m *MemStorage) AppendSegment(_ context.Context, id uint64, data []byte) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	seg, ok := m.segs[id]
	if !ok {
		seg = &memSegment{}
		m.segs[id] = seg
	}

	seg.data = append(seg.data, data...)

	return nil
}

// SyncSegment implements [Storage].
func (m *MemStorage) SyncSegment(_ context.Context, id uint64) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	seg, ok := m.segs[id]
	if !ok {
		return fmt.Errorf("%w: segment %d", ErrNotFound, id)
	}

	seg.synced, seg.durable = len(seg.data), true

	return nil
}

// RemoveSegment implements [Storage].
func (m *MemStorage) RemoveSegment(_ context.Context, id uint64) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	delete(m.segs, id)

	return nil
}

// Snapshots implements [Storage].
func (m *MemStorage) Snapshots(context.Context) ([]uint64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	return slices.Sorted(maps.Keys(m.snaps)), nil
}

// ReadSnapshot implements [Storage].
func (m *MemStorage) ReadSnapshot(_ context.Context, tick uint64) ([]byte, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	data, ok := m.snaps[tick]
	if !ok {
		return nil, fmt.Errorf("%w: snapshot %d", ErrNotFound, tick)
	}

	return slices.Clone(data), nil
}

// WriteSnapshot implements [Storage].
func (m *MemStorage) WriteSnapshot(_ context.Context, tick uint64, data []byte) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	m.snaps[tick] = slices.Clone(data)

	return nil
}

// RemoveSnapshot implements [Storage].
func (m *MemStorage) RemoveSnapshot(_ context.Context, tick uint64) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	delete(m.snaps, tick)

	return nil
}

// Close implements [Storage].
func (m *MemStorage) Close() error {
	return nil
}

// Clone returns an independent copy of the storage as it is now, synced or not: what a process
// killed at this moment leaves behind when the operating system survives.
func (m *MemStorage) Clone() *MemStorage {
	return m.copy(false)
}

// Crash returns an independent copy of the storage holding only what a crash of the whole machine
// keeps: synced segment bytes and written snapshots. Segments that were never synced are gone.
func (m *MemStorage) Crash() *MemStorage {
	return m.copy(true)
}

func (m *MemStorage) copy(crash bool) *MemStorage {
	m.mu.Lock()
	defer m.mu.Unlock()

	out := NewMemStorage()

	for id, seg := range m.segs {
		if !crash {
			out.segs[id] = &memSegment{data: slices.Clone(seg.data), synced: seg.synced, durable: seg.durable}
			continue
		}

		if seg.durable {
			out.segs[id] = &memSegment{data: slices.Clone(seg.data[:seg.synced]), synced: seg.synced, durable: true}
		}
	}

	for tick, data := range m.snaps {
		out.snaps[tick] = slices.Clone(data)
	}

	return out
}
