package world

import (
	"bytes"
	"fmt"
	"iter"
	"reflect"
	"unsafe"

	"github.com/argus-labs/world-engine/world/msgpack"
)

type syncMapEntry[K SyncKey, V any] struct {
	key     K
	val     V
	dead    bool
	dirty   bool
	deleted bool
}

// SyncMap is a public replicated keyed map with paged storage, deterministic insertion order,
// tombstone-until-commit deletes, and O(changed) dirty tracking.
type SyncMap[K SyncKey, V any] struct {
	s *syncMapStore[K, V]
}

// NewSyncMap registers a public replicated [SyncMap] under explicit wireName.
func NewSyncMap[K SyncKey, V any](reg *Registry, wireName string) SyncMap[K, V] {
	kt := reflect.TypeFor[K]()
	vt := reflect.TypeFor[V]()
	kc, vc, tid := reg.registerSyncMap(wireName, kt, vt)

	s := &syncMapStore[K, V]{
		w:        reg.w,
		name:     wireName,
		typeID:   tid,
		keyCoder: kc,
		valCoder: vc,
		index:    make(map[K]int),
	}
	reg.w.syncMaps = append(reg.w.syncMaps, s)

	return SyncMap[K, V]{s: s}
}

// Len returns the number of live rows.
func (m SyncMap[K, V]) Len() int { return m.s.live }

// Has reports whether k is present and live.
func (m SyncMap[K, V]) Has(k K) bool {
	idx, ok := m.s.index[k]
	return ok && !m.s.entry(idx).dead
}

// Get returns a copy of k's value and whether k is present. Do not mutate slices or maps returned
// by Get; use [SyncMap.Mut] or [SyncMap.Set] instead.
func (m SyncMap[K, V]) Get(k K) (V, bool) {
	idx, ok := m.s.index[k]
	if !ok {
		var zero V
		return zero, false
	}

	e := m.s.entry(idx)
	if e.dead {
		var zero V
		return zero, false
	}

	return e.val, true
}

// Mut marks k dirty and returns a pointer to its stored value. The pointer remains valid across
// inserts and deletes until the end of the current tick.
func (m SyncMap[K, V]) Mut(k K) (*V, bool) {
	s := m.s
	s.w.checkWritable("SyncMap.Mut")

	idx, ok := s.index[k]
	if !ok {
		return nil, false
	}

	e := s.entry(idx)
	if e.dead {
		return nil, false
	}

	s.markDirty(idx, e)

	return &e.val, true
}

// Set inserts or updates k's value and marks k dirty.
func (m SyncMap[K, V]) Set(k K, v V) {
	s := m.s
	s.w.checkWritable("SyncMap.Set")

	if idx, ok := s.index[k]; ok {
		e := s.entry(idx)
		if e.dead {
			e.dead = false
			s.live++
		}

		e.val = v
		s.markDirty(idx, e)

		return
	}

	idx := s.len
	s.grow(idx)

	e := s.entry(idx)
	e.key = k
	e.val = v
	e.dead = false
	e.dirty = false
	e.deleted = false
	s.index[k] = idx
	s.len++
	s.live++
	s.markDirty(idx, e)
}

// Delete tombstones k immediately and records a replicated delete at commit.
func (m SyncMap[K, V]) Delete(k K) bool {
	s := m.s
	s.w.checkWritable("SyncMap.Delete")

	idx, ok := s.index[k]
	if !ok {
		return false
	}

	e := s.entry(idx)
	if e.dead {
		return false
	}

	e.dead = true

	var zero V

	e.val = zero
	s.live--
	s.hasTombs = true

	if !e.deleted {
		e.deleted = true

		s.deletes = append(s.deletes, k)
	}

	return true
}

// All iterates over live entries in deterministic insertion order.
func (m SyncMap[K, V]) All() iter.Seq2[K, V] {
	s := m.s

	return func(yield func(K, V) bool) {
		n := s.len
		for i := range n {
			e := s.entry(i)
			if e.dead {
				continue
			}

			if !yield(e.key, e.val) {
				return
			}
		}
	}
}

// SyncMapReader provides type-erased read/sync/snapshot access for world/sync and world/server.
type SyncMapReader interface {
	Name() string
	TypeID() uint32
	Len() int
	AppendBaseline(dst []byte) []byte
	AppendDeltaUpserts(dst []byte) ([]byte, bool)
	AppendDeltaDeletes(dst []byte) ([]byte, bool)
	DecodeSnapshot(r *msgpack.Reader) error
	DebugEntries() []DebugEntry
}

// DebugEntry is one JSON-serializable row for HTTP /debug/state.
type DebugEntry struct {
	Key   any `json:"key"`
	Value any `json:"value"`
}

type syncMapInternal interface {
	SyncMapReader
	commit()
	reset()
	snapshotAudit(buf []byte) ([]byte, error)
	captureAudit()
}

type syncMapStore[K SyncKey, V any] struct {
	w        *World
	name     string
	typeID   uint32
	keyCoder *msgpack.Coder
	valCoder *msgpack.Coder

	pages    []*[pageSize]syncMapEntry[K, V]
	len      int
	live     int
	index    map[K]int
	hasTombs bool

	upserts []int
	deletes []K

	// audit holds last-committed encoded bytes per key for worldtest aliasing checks.
	audit map[K][]byte
}

func (s *syncMapStore[K, V]) Name() string   { return s.name }
func (s *syncMapStore[K, V]) TypeID() uint32 { return s.typeID }
func (s *syncMapStore[K, V]) Len() int       { return s.live }

func (s *syncMapStore[K, V]) entry(idx int) *syncMapEntry[K, V] {
	return &s.pages[idx>>pageShift][idx&pageMask]
}

func (s *syncMapStore[K, V]) grow(idx int) {
	page := idx >> pageShift
	for len(s.pages) <= page {
		s.pages = append(s.pages, new([pageSize]syncMapEntry[K, V]))
	}
}

func (s *syncMapStore[K, V]) markDirty(idx int, e *syncMapEntry[K, V]) {
	if !e.dirty {
		e.dirty = true

		s.upserts = append(s.upserts, idx)
	}
}

func (s *syncMapStore[K, V]) AppendBaseline(dst []byte) []byte {
	dst = msgpack.AppendArrayHeader(dst, s.live)
	for i := range s.len {
		e := s.entry(i)
		if e.dead {
			continue
		}

		dst = msgpack.AppendArrayHeader(dst, 2)
		dst = s.keyCoder.Append(dst, unsafe.Pointer(&e.key))
		dst = s.valCoder.Append(dst, unsafe.Pointer(&e.val))
	}

	return dst
}

func (s *syncMapStore[K, V]) AppendDeltaUpserts(dst []byte) ([]byte, bool) {
	count := 0

	for _, idx := range s.upserts {
		if !s.entry(idx).dead {
			count++
		}
	}

	if count == 0 {
		return dst, false
	}

	dst = msgpack.AppendArrayHeader(dst, count)

	for _, idx := range s.upserts {
		e := s.entry(idx)
		if e.dead {
			continue
		}

		dst = msgpack.AppendArrayHeader(dst, 2)
		dst = s.keyCoder.Append(dst, unsafe.Pointer(&e.key))
		dst = s.valCoder.Append(dst, unsafe.Pointer(&e.val))
	}

	return dst, true
}

func (s *syncMapStore[K, V]) AppendDeltaDeletes(dst []byte) ([]byte, bool) {
	count := 0

	for _, k := range s.deletes {
		if idx, ok := s.index[k]; ok && s.entry(idx).dead {
			count++
		}
	}

	if count == 0 {
		return dst, false
	}

	dst = msgpack.AppendArrayHeader(dst, count)

	for _, k := range s.deletes {
		idx, ok := s.index[k]
		if !ok || !s.entry(idx).dead {
			continue
		}

		key := k
		dst = s.keyCoder.Append(dst, unsafe.Pointer(&key))
	}

	return dst, true
}

func (s *syncMapStore[K, V]) DecodeSnapshot(r *msgpack.Reader) error {
	s.reset()

	n, err := r.ReadArrayLen()
	if err != nil {
		return fmt.Errorf("world: decode SyncMap %s: %w", s.name, err)
	}

	for range n {
		pairLen, err := r.ReadArrayLen()
		if err != nil || pairLen != 2 {
			return fmt.Errorf("world: decode SyncMap %s entry: %w", s.name, ErrCorruptSnapshot)
		}

		var k K
		if err := s.keyCoder.DecodeFrom(r, unsafe.Pointer(&k)); err != nil {
			return fmt.Errorf("world: decode SyncMap %s key: %w", s.name, err)
		}

		var v V
		if err := s.valCoder.DecodeFrom(r, unsafe.Pointer(&v)); err != nil {
			return fmt.Errorf("world: decode SyncMap %s value: %w", s.name, err)
		}

		idx := s.len
		s.grow(idx)
		e := s.entry(idx)
		e.key = k
		e.val = v
		e.dead = false
		s.index[k] = idx
		s.len++
		s.live++
	}

	return nil
}

func (s *syncMapStore[K, V]) DebugEntries() []DebugEntry {
	out := make([]DebugEntry, 0, s.live)
	for i := range s.len {
		e := s.entry(i)
		if e.dead {
			continue
		}

		out = append(out, DebugEntry{Key: e.key, Value: e.val})
	}

	return out
}

func (s *syncMapStore[K, V]) commit() {
	for _, idx := range s.upserts {
		if idx < s.len {
			s.entry(idx).dirty = false
		}
	}

	s.upserts = s.upserts[:0]

	for _, k := range s.deletes {
		if idx, ok := s.index[k]; ok && idx < s.len {
			s.entry(idx).deleted = false
		}
	}

	s.deletes = s.deletes[:0]

	if !s.hasTombs {
		return
	}

	write := 0

	for read := range s.len {
		src := s.entry(read)
		if src.dead {
			delete(s.index, src.key)
			continue
		}

		if write != read {
			dst := s.entry(write)
			*dst = *src
			s.index[dst.key] = write
		}

		write++
	}

	for i := write; i < s.len; i++ {
		*s.entry(i) = syncMapEntry[K, V]{}
	}

	s.len = write
	s.hasTombs = false
}

func (s *syncMapStore[K, V]) reset() {
	for i := range s.len {
		*s.entry(i) = syncMapEntry[K, V]{}
	}

	clear(s.index)
	s.len = 0
	s.live = 0
	s.hasTombs = false
	s.upserts = s.upserts[:0]
	s.deletes = s.deletes[:0]
	s.audit = nil
}

func (s *syncMapStore[K, V]) snapshotAudit(buf []byte) ([]byte, error) {
	if !s.valCoder.HasRefFields() || s.audit == nil {
		return buf, nil
	}

	for i := range s.len {
		e := s.entry(i)
		if e.dead || e.dirty {
			continue
		}

		prev, ok := s.audit[e.key]
		if !ok {
			continue
		}

		buf = s.valCoder.Append(buf[:0], unsafe.Pointer(&e.val))
		if !bytes.Equal(buf, prev) {
			return buf, fmt.Errorf("%w: SyncMap %s key %v mutated via Get without Set/Mut",
				ErrAliasedMutation, s.name, e.key)
		}
	}

	return buf, nil
}

func (s *syncMapStore[K, V]) captureAudit() {
	if !s.valCoder.HasRefFields() {
		return
	}

	if s.audit == nil {
		s.audit = make(map[K][]byte, s.live)
	} else {
		clear(s.audit)
	}

	for i := range s.len {
		e := s.entry(i)
		if e.dead {
			continue
		}

		s.audit[e.key] = s.valCoder.Append(nil, unsafe.Pointer(&e.val))
	}
}
