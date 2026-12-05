package cardinal

import (
	"fmt"
	"reflect"
)

type singletonUndo[T any] struct {
	oldVal    T
	prevDirty bool
}

type anySingleton interface {
	name() string
	visibility() Visibility
	elemType() reflect.Type
	beginTick()
	commitTick() (string, bool)
	rollbackTick()
	savepointMark() int
	rollbackTo(mark int)
}

type singleton[T any] struct {
	wireName  string
	vis       Visibility
	goType    reflect.Type
	hasRefs   bool
	val       T
	dirty     bool
	recording bool
	undo      []singletonUndo[T]
}

func newSingleton[T any](wireName string, vis Visibility) *singleton[T] {
	goType := reflect.TypeFor[T]()

	return &singleton[T]{
		wireName: wireName,
		vis:      vis,
		goType:   goType,
		hasRefs:  typeHasRefs(goType),
		undo:     make([]singletonUndo[T], 0, 8),
	}
}

func (s *singleton[T]) name() string           { return s.wireName }
func (s *singleton[T]) visibility() Visibility { return s.vis }
func (s *singleton[T]) elemType() reflect.Type { return s.goType }

func (s *singleton[T]) beginTick() {
	s.recording = true
	s.dirty = false
	s.undo = s.undo[:0]
}

func (s *singleton[T]) get() T {
	return s.val
}

func (s *singleton[T]) mut() *T {
	if s.recording {
		s.undo = append(s.undo, singletonUndo[T]{
			oldVal:    cloneValue(s.val, s.hasRefs),
			prevDirty: s.dirty,
		})
	}

	s.dirty = true

	return &s.val
}

func (s *singleton[T]) set(v T) {
	if s.recording {
		s.undo = append(s.undo, singletonUndo[T]{
			oldVal:    cloneValue(s.val, s.hasRefs),
			prevDirty: s.dirty,
		})
	}

	s.dirty = true
	s.val = v
}

func (s *singleton[T]) savepointMark() int {
	return len(s.undo)
}

func (s *singleton[T]) rollbackTo(mark int) {
	for i := len(s.undo) - 1; i >= mark; i-- {
		s.val = s.undo[i].oldVal
		s.dirty = s.undo[i].prevDirty
	}

	s.undo = s.undo[:mark]
}

func (s *singleton[T]) commitTick() (string, bool) {
	wasDirty := s.dirty
	s.dirty = false
	s.recording = false
	s.undo = s.undo[:0]

	return s.wireName, wasDirty
}

func (s *singleton[T]) rollbackTick() {
	s.rollbackTo(0)
	s.dirty = false
	s.recording = false
}

// ReadSingleton is read-only access to a module singleton.
type ReadSingleton[T any] struct {
	cell *singleton[T]
}

// Get returns a copy of the singleton's current value.
func (r ReadSingleton[T]) Get() T {
	return r.cell.get()
}

func (ReadSingleton[T]) bindField(b *systemBinder, field reflect.Value) error {
	cell, err := lookupSingleton[T](b.shard)
	if err != nil {
		return err
	}

	b.access.addRead(resourceKey{kind: resSingleton, typ: cell.goType})
	field.Set(reflect.ValueOf(ReadSingleton[T]{cell: cell}))

	return nil
}

// WriteSingleton is read-write access to a module singleton.
type WriteSingleton[T any] struct {
	ReadSingleton[T]
}

// Mut returns a pointer to the singleton value, valid until the system returns, and marks it dirty.
func (w WriteSingleton[T]) Mut() *T {
	return w.cell.mut()
}

// Set replaces the singleton value and marks it dirty.
func (w WriteSingleton[T]) Set(v T) {
	w.cell.set(v)
}

func (WriteSingleton[T]) bindField(b *systemBinder, field reflect.Value) error {
	cell, err := lookupSingleton[T](b.shard)
	if err != nil {
		return err
	}

	b.access.addWrite(resourceKey{kind: resSingleton, typ: cell.goType})
	b.addWriteSingleton(cell)
	field.Set(reflect.ValueOf(WriteSingleton[T]{ReadSingleton[T]{cell: cell}}))

	return nil
}

func lookupSingleton[T any](s *Shard) (*singleton[T], error) {
	goType := reflect.TypeFor[T]()

	raw, ok := s.singletonsByType[goType]
	if !ok {
		return nil, fmt.Errorf("%w: singleton %s", ErrUndeclaredType, goType.String())
	}

	cell, ok := raw.(*singleton[T])
	if !ok {
		return nil, fmt.Errorf("%w: singleton %s type mismatch", ErrInvalidType, goType.String())
	}

	return cell, nil
}
