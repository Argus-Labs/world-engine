package world

import (
	"bytes"
	"fmt"
	"iter"
	"reflect"
	"unsafe"

	"github.com/argus-labs/world-engine/world/msgpack"
)

type syncPlayerEntry[T any] struct {
	id      Identity
	val     T
	dead    bool
	dirty   bool
	deleted bool
}

// SyncPlayer holds private per-player state keyed by [Identity]. Each connected session receives
// only its own identity's value.
type SyncPlayer[T any] struct {
	s *syncPlayerStore[T]
}

// NewSyncPlayer registers a private per-player [SyncPlayer] store under explicit wireName.
func NewSyncPlayer[T any](reg *Registry, wireName string) SyncPlayer[T] {
	vt := reflect.TypeFor[T]()
	vc, tid := reg.registerType(wireName, msgpack.KindSyncPlayer, vt)

	s := &syncPlayerStore[T]{
		w:      reg.w,
		name:   wireName,
		typeID: tid,
		coder:  vc,
		index:  make(map[Identity]int),
	}
	reg.w.syncPlayers = append(reg.w.syncPlayers, s)

	return SyncPlayer[T]{s: s}
}

// Len returns how many identities currently hold a value.
func (p SyncPlayer[T]) Len() int { return p.s.live }

// Has reports whether id has a live value.
func (p SyncPlayer[T]) Has(id Identity) bool {
	idx, ok := p.s.index[id]
	return ok && !p.s.entry(idx).dead
}

// Get returns a copy of id's value and whether id has one.
func (p SyncPlayer[T]) Get(id Identity) (T, bool) {
	idx, ok := p.s.index[id]
	if !ok {
		var zero T
		return zero, false
	}

	e := p.s.entry(idx)
	if e.dead {
		var zero T
		return zero, false
	}

	return e.val, true
}

// Mut marks id dirty and returns a pointer to id's stored value.
func (p SyncPlayer[T]) Mut(id Identity) (*T, bool) {
	s := p.s
	s.w.checkWritable("SyncPlayer.Mut")

	idx, ok := s.index[id]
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

// Set inserts or replaces id's value and marks it dirty for id's session.
func (p SyncPlayer[T]) Set(id Identity, v T) {
	s := p.s
	s.w.checkWritable("SyncPlayer.Set")

	if idx, ok := s.index[id]; ok {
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
	e.id = id
	e.val = v
	e.dead = false
	e.dirty = false
	e.deleted = false
	s.index[id] = idx
	s.len++
	s.live++
	s.markDirty(idx, e)
}

// Delete removes id's value and records a replicated delete for id's session.
func (p SyncPlayer[T]) Delete(id Identity) bool {
	s := p.s
	s.w.checkWritable("SyncPlayer.Delete")

	idx, ok := s.index[id]
	if !ok {
		return false
	}

	e := s.entry(idx)
	if e.dead {
		return false
	}

	e.dead = true

	var zero T

	e.val = zero
	s.live--
	s.hasTombs = true

	if !e.deleted {
		e.deleted = true

		s.deletes = append(s.deletes, id)
	}

	return true
}

// All iterates over all live per-player entries in insertion order.
func (p SyncPlayer[T]) All() iter.Seq2[Identity, T] {
	s := p.s

	return func(yield func(Identity, T) bool) {
		n := s.len
		for i := range n {
			e := s.entry(i)
			if e.dead {
				continue
			}

			if !yield(e.id, e.val) {
				return
			}
		}
	}
}

// SyncPlayerReader provides type-erased per-player sync/snapshot/debug access.
type SyncPlayerReader interface {
	Name() string
	TypeID() uint32
	Len() int
	AppendForIdentity(dst []byte, id Identity) ([]byte, bool)
	DirtyUpserts() []Identity
	DirtyDeletes() []Identity
	AppendAllSnapshot(dst []byte) []byte
	DecodeSnapshot(r *msgpack.Reader) error
	DebugEntries() []DebugEntry
}

type syncPlayerInternal interface {
	SyncPlayerReader
	commit()
	reset()
	snapshotAudit(buf []byte) ([]byte, error)
	captureAudit()
}

type syncPlayerStore[T any] struct {
	w      *World
	name   string
	typeID uint32
	coder  *msgpack.Coder

	pages    []*[pageSize]syncPlayerEntry[T]
	len      int
	live     int
	index    map[Identity]int
	hasTombs bool

	upserts    []int
	upsertIDs  []Identity
	deletes    []Identity
	deletedIDs []Identity

	audit map[Identity][]byte
}

func (s *syncPlayerStore[T]) Name() string   { return s.name }
func (s *syncPlayerStore[T]) TypeID() uint32 { return s.typeID }
func (s *syncPlayerStore[T]) Len() int       { return s.live }

func (s *syncPlayerStore[T]) entry(idx int) *syncPlayerEntry[T] {
	return &s.pages[idx>>pageShift][idx&pageMask]
}

func (s *syncPlayerStore[T]) grow(idx int) {
	page := idx >> pageShift
	for len(s.pages) <= page {
		s.pages = append(s.pages, new([pageSize]syncPlayerEntry[T]))
	}
}

func (s *syncPlayerStore[T]) markDirty(idx int, e *syncPlayerEntry[T]) {
	if !e.dirty {
		e.dirty = true

		s.upserts = append(s.upserts, idx)
	}
}

func (s *syncPlayerStore[T]) AppendForIdentity(dst []byte, id Identity) ([]byte, bool) {
	idx, ok := s.index[id]
	if !ok {
		return dst, false
	}

	e := s.entry(idx)
	if e.dead {
		return dst, false
	}

	return s.coder.Append(dst, unsafe.Pointer(&e.val)), true
}

func (s *syncPlayerStore[T]) DirtyUpserts() []Identity {
	s.upsertIDs = s.upsertIDs[:0]
	for _, idx := range s.upserts {
		e := s.entry(idx)
		if !e.dead {
			s.upsertIDs = append(s.upsertIDs, e.id)
		}
	}

	return s.upsertIDs
}

func (s *syncPlayerStore[T]) DirtyDeletes() []Identity {
	s.deletedIDs = s.deletedIDs[:0]
	for _, id := range s.deletes {
		if idx, ok := s.index[id]; ok && s.entry(idx).dead {
			s.deletedIDs = append(s.deletedIDs, id)
		}
	}

	return s.deletedIDs
}

func (s *syncPlayerStore[T]) AppendAllSnapshot(dst []byte) []byte {
	dst = msgpack.AppendArrayHeader(dst, s.live)
	for i := range s.len {
		e := s.entry(i)
		if e.dead {
			continue
		}

		dst = msgpack.AppendArrayHeader(dst, 2)
		dst = msgpack.AppendString(dst, string(e.id))
		dst = s.coder.Append(dst, unsafe.Pointer(&e.val))
	}

	return dst
}

func (s *syncPlayerStore[T]) DecodeSnapshot(r *msgpack.Reader) error {
	s.reset()

	n, err := r.ReadArrayLen()
	if err != nil {
		return fmt.Errorf("world: decode SyncPlayer %s: %w", s.name, err)
	}

	for range n {
		pairLen, err := r.ReadArrayLen()
		if err != nil || pairLen != 2 {
			return fmt.Errorf("world: decode SyncPlayer %s entry: %w", s.name, ErrCorruptSnapshot)
		}

		rawID, err := r.ReadString()
		if err != nil {
			return fmt.Errorf("world: decode SyncPlayer %s identity: %w", s.name, err)
		}

		var v T
		if err := s.coder.DecodeFrom(r, unsafe.Pointer(&v)); err != nil {
			return fmt.Errorf("world: decode SyncPlayer %s value: %w", s.name, err)
		}

		idx := s.len
		s.grow(idx)
		e := s.entry(idx)
		e.id = Identity(rawID)
		e.val = v
		e.dead = false
		s.index[e.id] = idx
		s.len++
		s.live++
	}

	return nil
}

func (s *syncPlayerStore[T]) DebugEntries() []DebugEntry {
	out := make([]DebugEntry, 0, s.live)
	for i := range s.len {
		e := s.entry(i)
		if e.dead {
			continue
		}

		out = append(out, DebugEntry{Key: string(e.id), Value: e.val})
	}

	return out
}

func (s *syncPlayerStore[T]) commit() {
	for _, idx := range s.upserts {
		if idx < s.len {
			s.entry(idx).dirty = false
		}
	}

	s.upserts = s.upserts[:0]

	for _, id := range s.deletes {
		if idx, ok := s.index[id]; ok && idx < s.len {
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
			delete(s.index, src.id)
			continue
		}

		if write != read {
			dst := s.entry(write)
			*dst = *src
			s.index[dst.id] = write
		}

		write++
	}

	for i := write; i < s.len; i++ {
		*s.entry(i) = syncPlayerEntry[T]{}
	}

	s.len = write
	s.hasTombs = false
}

func (s *syncPlayerStore[T]) reset() {
	for i := range s.len {
		*s.entry(i) = syncPlayerEntry[T]{}
	}

	clear(s.index)
	s.len = 0
	s.live = 0
	s.hasTombs = false
	s.upserts = s.upserts[:0]
	s.deletes = s.deletes[:0]
	s.audit = nil
}

func (s *syncPlayerStore[T]) snapshotAudit(buf []byte) ([]byte, error) {
	if !s.coder.HasRefFields() || s.audit == nil {
		return buf, nil
	}

	for i := range s.len {
		e := s.entry(i)
		if e.dead || e.dirty {
			continue
		}

		prev, ok := s.audit[e.id]
		if !ok {
			continue
		}

		buf = s.coder.Append(buf[:0], unsafe.Pointer(&e.val))
		if !bytes.Equal(buf, prev) {
			return buf, fmt.Errorf("%w: SyncPlayer %s identity %q mutated via Get without Set/Mut",
				ErrAliasedMutation, s.name, e.id)
		}
	}

	return buf, nil
}

func (s *syncPlayerStore[T]) captureAudit() {
	if !s.coder.HasRefFields() {
		return
	}

	if s.audit == nil {
		s.audit = make(map[Identity][]byte, s.live)
	} else {
		clear(s.audit)
	}

	for i := range s.len {
		e := s.entry(i)
		if e.dead {
			continue
		}

		s.audit[e.id] = s.coder.Append(nil, unsafe.Pointer(&e.val))
	}
}
