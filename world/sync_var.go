package world

import (
	"bytes"
	"fmt"
	"reflect"
	"unsafe"

	"github.com/argus-labs/world-engine/world/msgpack"
)

// SyncVar is a public replicated singleton value with O(1) dirty tracking.
type SyncVar[T any] struct {
	s *syncVarStore[T]
}

// NewSyncVar registers a public replicated [SyncVar] under explicit wireName.
func NewSyncVar[T any](reg *Registry, wireName string) SyncVar[T] {
	vt := reflect.TypeFor[T]()
	vc, tid := reg.registerType(wireName, msgpack.KindSyncVar, vt)

	s := &syncVarStore[T]{
		w:      reg.w,
		name:   wireName,
		typeID: tid,
		coder:  vc,
	}
	vc.InitMaps(unsafe.Pointer(&s.val))
	reg.w.syncVars = append(reg.w.syncVars, s)

	return SyncVar[T]{s: s}
}

// Get returns a copy of the stored value. Do not mutate slices or maps returned by Get; use
// [SyncVar.Mut] or [SyncVar.Set] instead.
func (v SyncVar[T]) Get() T { return v.s.val }

// Mut marks the singleton dirty and returns a pointer to the stored value.
func (v SyncVar[T]) Mut() *T {
	v.s.w.checkWritable("SyncVar.Mut")
	v.s.dirty = true

	return &v.s.val
}

// Set replaces the stored value and marks the singleton dirty.
func (v SyncVar[T]) Set(val T) {
	v.s.w.checkWritable("SyncVar.Set")
	v.s.val = val
	v.s.dirty = true
}

// SyncVarReader provides type-erased sync/snapshot/debug access to a [SyncVar].
type SyncVarReader interface {
	Name() string
	TypeID() uint32
	Dirty() bool
	AppendValue(dst []byte) []byte
	DecodeSnapshot(r *msgpack.Reader) error
	DebugValue() any
}

type syncVarInternal interface {
	SyncVarReader
	commit()
	reset()
	snapshotAudit(buf []byte) ([]byte, error)
	captureAudit()
}

type syncVarStore[T any] struct {
	w      *World
	name   string
	typeID uint32
	coder  *msgpack.Coder
	val    T
	dirty  bool
	audit  []byte
}

func (s *syncVarStore[T]) Name() string   { return s.name }
func (s *syncVarStore[T]) TypeID() uint32 { return s.typeID }
func (s *syncVarStore[T]) Dirty() bool    { return s.dirty }

func (s *syncVarStore[T]) AppendValue(dst []byte) []byte {
	return s.coder.Append(dst, unsafe.Pointer(&s.val))
}

func (s *syncVarStore[T]) DecodeSnapshot(r *msgpack.Reader) error {
	var v T
	if err := s.coder.DecodeFrom(r, unsafe.Pointer(&v)); err != nil {
		return fmt.Errorf("world: decode SyncVar %s: %w", s.name, err)
	}

	s.val = v
	s.dirty = false
	s.audit = nil

	return nil
}

func (s *syncVarStore[T]) DebugValue() any { return s.val }

func (s *syncVarStore[T]) commit() {
	s.dirty = false
}

func (s *syncVarStore[T]) reset() {
	var zero T

	s.val = zero
	s.coder.InitMaps(unsafe.Pointer(&s.val))
	s.dirty = false
	s.audit = nil
}

func (s *syncVarStore[T]) snapshotAudit(buf []byte) ([]byte, error) {
	if !s.coder.HasRefFields() || s.audit == nil || s.dirty {
		return buf, nil
	}

	buf = s.coder.Append(buf[:0], unsafe.Pointer(&s.val))
	if !bytes.Equal(buf, s.audit) {
		return buf, fmt.Errorf("%w: SyncVar %s mutated via Get without Set/Mut", ErrAliasedMutation, s.name)
	}

	return buf, nil
}

func (s *syncVarStore[T]) captureAudit() {
	if !s.coder.HasRefFields() {
		return
	}

	s.audit = s.coder.Append(nil, unsafe.Pointer(&s.val))
}
