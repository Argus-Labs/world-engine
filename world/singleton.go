package world

import (
	"fmt"
	"reflect"
	"slices"
	"unsafe"
)

// Singleton declares a single value, zero when the world starts. It takes a Visibility and
// PerWorld; by default a reset of the run zeroes it.
func Singleton[T any](opts ...Option) Part {
	return singletonPart[T]{opts: slices.Clone(opts)}
}

type singletonPart[T any] struct {
	opts []Option
}

func (singletonPart[T]) part() {}

func (p singletonPart[T]) install(b *worldBuilder, module moduleRef, _ *StageName) error {
	entry, plan, err := declare[T](b, module, KindSingleton, p.opts)
	if err != nil {
		return err
	}

	cell := newSingleton[T](entry, plan)
	b.world.singletons = append(b.world.singletons, cell)
	b.world.singletonsByType[entry.Type] = cell

	return nil
}

// ReadSingleton is read-only access to a singleton.
type ReadSingleton[T any] struct {
	cell *singleton[T]
}

// Get returns a copy of the singleton's current value.
func (r ReadSingleton[T]) Get() T {
	return r.cell.val
}

func (ReadSingleton[T]) bindField(b *systemBinder, field reflect.Value) error {
	cell, err := lookupSingleton[T](b.world)
	if err != nil {
		return err
	}

	b.access.addRead(cell.entry)
	field.Set(reflect.ValueOf(ReadSingleton[T]{cell: cell}))

	return nil
}

// WriteSingleton is read-write access to a singleton.
type WriteSingleton[T any] struct {
	ReadSingleton[T]
}

// Mut returns a pointer to the singleton's value, valid until the system returns. As with a table
// row, the singleton is reported changed only if its value at commit differs from its value when
// the tick started.
func (w WriteSingleton[T]) Mut() *T {
	return w.cell.mut()
}

// Set replaces the singleton's value.
func (w WriteSingleton[T]) Set(v T) {
	*w.cell.mut() = v
}

func (WriteSingleton[T]) bindField(b *systemBinder, field reflect.Value) error {
	cell, err := lookupSingleton[T](b.world)
	if err != nil {
		return err
	}

	b.access.addWrite(cell.entry)
	b.addWriteSingleton(cell)
	field.Set(reflect.ValueOf(WriteSingleton[T]{ReadSingleton[T]{cell: cell}}))

	return nil
}

func lookupSingleton[T any](s *World) (*singleton[T], error) {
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

// singletonBase is the part of a singleton that does not depend on its type.
type singletonBase struct {
	entry *SchemaEntry
	plan  *typePlan
	seed  uint64
	hash  uint64 // the value's hash as of the last commit
	ptr   unsafe.Pointer
	// touched is set once the value has a tick-start shadow.
	touched bool
}

// digest returns the singleton's part of the world digest.
func (s *singletonBase) digest() uint64 {
	return fold(s.hash^s.seed, hashK2)
}

func (s *singletonBase) scratchHash() uint64 {
	return s.plan.hash(hashK0, s.ptr)
}

// anySingleton is a singleton whose type the caller does not know.
type anySingleton interface {
	base() *singletonBase
	captureImage()
	restoreImage()
	dropImage()
	// commit settles whether the value changed this tick.
	commit() bool
	// commitReset zeroes the value, as a reset of the run does to a singleton that is not PerWorld,
	// and reports whether that differs from the value when the tick started.
	commitReset() bool
	abort()
	checkpoint() singletonCheckpoint
	zero()
	copyFrom(src unsafe.Pointer)
}

// singleton stores one value of type T. It follows the same rules as a table row: the first
// write of a tick takes a shadow, and it counts as changed only if its value at commit differs.
type singleton[T any] struct {
	singletonBase

	val    T
	shadow T
	// image is the value when the open savepoint started.
	image T
}

func newSingleton[T any](entry *SchemaEntry, plan *typePlan) *singleton[T] {
	s := &singleton[T]{}
	s.entry, s.plan, s.seed = entry, plan, nameSeed(entry.Name)
	s.ptr = unsafe.Pointer(&s.val)
	s.hash = s.scratchHash()

	return s
}

func (s *singleton[T]) base() *singletonBase { return &s.singletonBase }

func (s *singleton[T]) mut() *T {
	if !s.touched {
		s.shadow = s.val
		s.touched = true
	}

	return &s.val
}

func (s *singleton[T]) captureImage() { s.image = s.val }

func (s *singleton[T]) restoreImage() { s.val = s.image }

func (s *singleton[T]) dropImage() {
	if s.plan.pointers {
		var zero T

		s.image = zero
	}
}

func (s *singleton[T]) commit() bool {
	if !s.touched {
		return false
	}

	s.touched = false
	changed := false

	if !s.plan.equal(unsafe.Pointer(&s.shadow), s.ptr) {
		s.hash = s.scratchHash()
		changed = true
	}

	s.dropShadow()

	return changed
}

func (s *singleton[T]) commitReset() bool {
	var zero T

	start := &s.val
	if s.touched {
		start = &s.shadow
	}

	changed := !s.plan.equal(unsafe.Pointer(start), unsafe.Pointer(&zero))

	s.val = zero
	s.touched = false
	s.hash = s.scratchHash()
	s.dropShadow()

	return changed
}

func (s *singleton[T]) abort() {
	if s.touched {
		s.val = s.shadow
		s.touched = false
	}

	s.dropShadow()
	s.dropImage()
}

func (s *singleton[T]) dropShadow() {
	if s.plan.pointers {
		var zero T

		s.shadow = zero
	}
}

func (s *singleton[T]) zero() {
	var zero T

	s.val = zero
	s.touched = false
	s.hash = s.scratchHash()
}

func (s *singleton[T]) copyFrom(src unsafe.Pointer) {
	s.val = *(*T)(src)
	s.hash = s.scratchHash()
}
