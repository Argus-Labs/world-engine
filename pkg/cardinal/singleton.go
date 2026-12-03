package cardinal

import (
	"errors"

	"github.com/argus-labs/world-engine/pkg/assert"
	"github.com/rotisserie/eris"
)

// Singleton is a typed, world-bound handle to a single world-scoped component instance of type T.
// Obtain a handle from World.RegisterSingleton or World.Singleton, or declare a Singleton[T] field
// on a System struct to have it auto-wired at RegisterSystem.
//
// Internally, a singleton is stored as a regular component T on one dedicated entity, so it
// participates automatically in snapshots, restores, resets, alias checking, and debug
// introspection with zero schema overhead. Get lazily creates the backing entity on first access
// (or re-attaches to the restored entity after Snapshot/Restore) and caches its EntityID for
// zero-allocation steady-state reads.
type Singleton[T any] struct {
	s *componentStore[T]
}

// RegisterSingleton registers a world-scoped singleton component type T before world startup and
// returns its typed Singleton[T] handle. Registering the same type again returns the same handle.
func (w *World) RegisterSingleton[T any]() Singleton[T] {
	c := w.RegisterComponent[T]()
	return Singleton[T](c)
}

// Singleton returns the typed Singleton[T] handle for an already-registered component type T.
// It panics if T was not registered with RegisterSingleton or RegisterComponent.
func (w *World) Singleton[T any]() Singleton[T] {
	c := w.Component[T]()
	return Singleton[T](c)
}

// Name returns the singleton component's registered wire/snapshot name.
func (s Singleton[T]) Name() string {
	if s.s == nil {
		panicZeroHandle[T]("Singleton")
	}

	return s.s.Name()
}

// Get returns a mutable pointer to the singleton value, creating the backing entity with the zero
// value of T on first access or re-attaching to the restored entity after a snapshot restore.
// Mutating the returned pointer updates the singleton directly without calling Set.
// Panics if more than one entity holds component T.
func (s Singleton[T]) Get() *T {
	if s.s == nil {
		panicZeroHandle[T]("Singleton")
	}

	if eid := s.s.data.singletonEID; eid != 0 {
		if ptr, ok := s.s.Get(eid); ok {
			return ptr
		}
	}

	return s.resolveOrCreate()
}

// Set replaces the singleton's value in place without changing its storage address, creating the
// backing entity if it does not yet exist, and returns a mutable pointer to the stored value.
//
// As with Component.Set, val is stored shallowly: do not share mutable slices, maps, or pointers
// with other components or entities.
func (s Singleton[T]) Set(val T) *T {
	ptr := s.Get()
	*ptr = val

	return ptr
}

// EntityID returns the live EntityID backing this singleton, creating it with the zero value of T
// if it does not yet exist.
func (s Singleton[T]) EntityID() EntityID {
	_ = s.Get()
	return s.s.data.singletonEID
}

func (s Singleton[T]) resolveOrCreate() *T {
	eid, ptr, err := s.s.Single()
	if err == nil {
		s.s.data.singletonEID = eid
		return ptr
	}

	if errors.Is(err, ErrSingleMultipleResult) {
		panic(eris.Errorf(
			"cardinal: Singleton[%s] expected at most 1 entity, found %d", s.s.name, s.s.data.count,
		))
	}

	assert.That(errors.Is(err, ErrSingleNoResult), "unexpected Single error: %v", err)

	eid = s.s.ws.newEntity()

	var zero T

	ptr, setErr := s.s.Set(eid, zero)
	assert.That(setErr == nil, "freshly created singleton entity was not alive: %v", setErr)

	s.s.data.singletonEID = eid

	return ptr
}

func (s Singleton[T]) bindFromWorld(w *World, tag string) any {
	rejectHandleTag(tag)

	if s.s != nil {
		requireSameWorld(s.s.ownerState() == w.state)

		return nil
	}

	return w.Singleton[T]()
}
