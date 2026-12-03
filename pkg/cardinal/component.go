package cardinal

import (
	"fmt"
	"iter"
	"math"
	"reflect"

	"github.com/argus-labs/world-engine/pkg/assert"
	"github.com/rotisserie/eris"
)

// AnyComponent is implemented by every Component[T] handle and accepted by Query, With, and Without.
type AnyComponent interface {
	store() anyComponentStore
}

// Component is a typed, world-bound handle to one registered component store.
// Obtain a handle from World.RegisterComponent or World.Component; keeping it on a system struct or
// closure avoids runtime registry lookups and turns missing registrations into wiring-time errors.
//
// Get, MustGet, Set, and All return *T directly into stable-address storage so callers mutate
// fields in place without calling Set again. Pointers stay valid across entity creation, other
// entities' destruction, and adding or removing other components; they become invalid when this
// entity's T is removed, this entity is destroyed, or the world resets/restores (outside release
// builds, freed slots are quarantined and checked at end of tick for stale-pointer writes).
// EntityIDs are scoped to the world that created them; do not pass an EntityID from another world.
type Component[T any] struct {
	s *componentStore[T]
}

// Name returns the component's registered wire/snapshot name.
func (c Component[T]) Name() string {
	if c.s == nil {
		panicZeroHandle[T]("Component")
	}

	return c.s.Name()
}

// Len returns the number of live entities currently holding this component.
func (c Component[T]) Len() int {
	if c.s == nil {
		panicZeroHandle[T]("Component")
	}

	return c.s.Len()
}

// Has reports whether live entity eid currently holds this component.
func (c Component[T]) Has(eid EntityID) bool {
	if c.s == nil {
		panicZeroHandle[T]("Component")
	}

	return c.s.Has(eid)
}

// Get returns a mutable pointer to eid's component and true, or (nil, false) if eid is absent or
// does not hold this component. Mutating the returned pointer updates the component directly.
func (c Component[T]) Get(eid EntityID) (*T, bool) {
	if c.s == nil {
		panicZeroHandle[T]("Component")
	}

	return c.s.Get(eid)
}

// MustGet returns a mutable pointer to eid's component. It panics if eid is absent or does not
// hold this component. Use Get when the component or entity is optional.
func (c Component[T]) MustGet(eid EntityID) *T {
	if c.s == nil {
		panicZeroHandle[T]("Component")
	}

	ptr, err := c.s.GetOrErr(eid)
	if err != nil {
		panic(err)
	}

	return ptr
}

// Set attaches val to eid if absent, or replaces eid's existing value in place without changing
// its address, returning a mutable pointer to the stored value. It panics if eid is not alive.
//
// val is stored shallowly: do not attach the same slice backing array, map, or pointer to two
// entities or component fields (clone first), otherwise live and snapshot-restored worlds diverge.
func (c Component[T]) Set(eid EntityID, val T) *T {
	if c.s == nil {
		panicZeroHandle[T]("Component")
	}

	ptr, err := c.s.Set(eid, val)
	if err != nil {
		panic(err)
	}

	return ptr
}

// Remove detaches this component from eid, doing nothing if it is already absent on a live entity.
// It panics if eid is not alive.
func (c Component[T]) Remove(eid EntityID) {
	if c.s == nil {
		panicZeroHandle[T]("Component")
	}

	if err := c.s.Remove(eid); err != nil {
		panic(err)
	}
}

// All yields every live entity holding this component paired with a mutable pointer to its value,
// in deterministic ascending EntityID index order. Structural mutations during iteration are safe.
func (c Component[T]) All() iter.Seq2[EntityID, *T] {
	return func(yield func(EntityID, *T) bool) {
		if c.s == nil {
			panicZeroHandle[T]("Component")
		}

		c.s.Iter(yield)
	}
}

// Single returns the sole entity and mutable component pointer in this store, or ErrSingleNoResult /
// ErrSingleMultipleResult if the count is not 1.
func (c Component[T]) Single() (EntityID, *T, error) {
	if c.s == nil {
		panicZeroHandle[T]("Component")
	}

	return c.s.Single()
}

// Update invokes fn with a mutable pointer to eid's component if eid is alive and holds this
// component, returning true. Otherwise it does nothing and returns false.
func (c Component[T]) Update(eid EntityID, fn func(*T)) bool {
	if c.s == nil {
		panicZeroHandle[T]("Component")
	}

	ptr, ok := c.s.Get(eid)
	if !ok {
		return false
	}

	fn(ptr)

	return true
}

// GetOrSet returns a mutable pointer to eid's existing component, or attaches defaultVal if eid
// does not yet hold this component. Panics if eid is not alive.
func (c Component[T]) GetOrSet(eid EntityID, defaultVal T) *T {
	if c.s == nil {
		panicZeroHandle[T]("Component")
	}

	if ptr, ok := c.s.Get(eid); ok {
		return ptr
	}

	return c.Set(eid, defaultVal)
}

// Values returns a slice of copies of every live component value in ascending EntityID index order.
func (c Component[T]) Values() []T {
	if c.s == nil {
		panicZeroHandle[T]("Component")
	}

	out := make([]T, 0, c.s.Len())
	c.s.Iter(func(_ EntityID, ptr *T) bool {
		out = append(out, *ptr)
		return true
	})

	return out
}

// First returns the first live entity and mutable component pointer in ascending EntityID index
// order, or (0, nil, false) if the store is empty.
func (c Component[T]) First() (EntityID, *T, bool) {
	if c.s == nil {
		panicZeroHandle[T]("Component")
	}

	var (
		foundEID EntityID
		foundPtr *T
		found    bool
	)

	c.s.Iter(func(eid EntityID, ptr *T) bool {
		foundEID = eid
		foundPtr = ptr
		found = true

		return false
	})

	return foundEID, foundPtr, found
}

// Find returns the first live entity and mutable component pointer (in ascending EntityID index
// order) for which pred returns true, or (0, nil, false) if none match.
func (c Component[T]) Find(pred func(EntityID, *T) bool) (EntityID, *T, bool) {
	if c.s == nil {
		panicZeroHandle[T]("Component")
	}

	var (
		foundEID EntityID
		foundPtr *T
		found    bool
	)

	c.s.Iter(func(eid EntityID, ptr *T) bool {
		if pred(eid, ptr) {
			foundEID = eid
			foundPtr = ptr
			found = true

			return false
		}

		return true
	})

	return foundEID, foundPtr, found
}

func (c Component[T]) store() anyComponentStore {
	if c.s == nil {
		return nil
	}

	return c.s
}

func (c Component[T]) bindFromWorld(w *World, tag string) any {
	rejectHandleTag(tag)

	if c.s != nil {
		requireSameWorld(c.s.ownerState() == w.state)

		return nil
	}

	return w.Component[T]()
}

//go:noinline
func panicZeroHandle[T any](kind string) {
	panic(fmt.Sprintf(
		"cardinal: zero %s[%T] handle; obtain one from World.Register%s or World.%s",
		kind, *new(T), kind, kind,
	))
}

// componentID is a unique identifier for a registered component type.
type componentID = uint32

// maxComponentID is the maximum number of component types that can be registered.
const maxComponentID = math.MaxUint32 - 1

// componentManager manages component type registration and lookup.
type componentManager struct {
	nextID    componentID            // The next available component ID
	catalog   map[string]componentID // Component name -> component ID
	factories []storeFactory         // Component ID -> store factory
	names     []string               // Component ID -> name
	types     []reflect.Type         // Component ID -> registered Go type
}

func newComponentManager() componentManager {
	return componentManager{
		nextID:    0,
		catalog:   make(map[string]componentID),
		factories: make([]storeFactory, 0),
		names:     make([]string, 0),
		types:     make([]reflect.Type, 0),
	}
}

// register registers component type T under name and returns its ID and whether it was newly added.
// Registering the same type again is a no-op. Reusing a name for another type returns an error.
func (cm *componentManager) register[T any](name string) (componentID, bool, error) {
	if err := validateComponentName(name); err != nil {
		return 0, false, err
	}

	typ := reflect.TypeFor[T]()
	if err := validateComponentType(typ); err != nil {
		return 0, false, eris.Wrapf(err, "component %s", name)
	}

	if cid, exists := cm.catalog[name]; exists {
		if cm.types[cid] != typ {
			return 0, false, eris.Errorf("component %s already registered with a different type", name)
		}

		return cid, false, nil
	}

	if cm.nextID > maxComponentID {
		return 0, false, eris.New("max number of components exceeded")
	}

	registerCodec[T]()

	cid := cm.nextID
	cm.catalog[name] = cid
	cm.factories = append(cm.factories, newStoreFactory[T]())
	cm.names = append(cm.names, name)
	cm.types = append(cm.types, typ)
	cm.nextID++
	assert.That(int(cm.nextID) == len(cm.factories), "component id doesn't match number of components")

	return cid, true, nil
}

func (cm *componentManager) getID(name string) (componentID, error) {
	id, exists := cm.catalog[name]
	if !exists {
		return 0, eris.Wrapf(errComponentNotFound, "component %s", name)
	}

	return id, nil
}

func (cm *componentManager) lookup(name string, typ reflect.Type) (componentID, error) {
	cid, err := cm.getID(name)
	if err != nil {
		return 0, err
	}

	if cm.types[cid] != typ {
		return 0, eris.Wrapf(errComponentNotFound, "component %s is registered with a different type", name)
	}

	return cid, nil
}

func registerComponentStore[T any](ws *ecsState, name string) (*componentStore[T], error) {
	cid, created, err := ws.components.register[T](name)
	if err != nil {
		return nil, err
	}

	if created {
		store := newComponentStore[T](ws, cid, name)
		ws.stores = append(ws.stores, store)
		assert.That(len(ws.stores) == int(ws.components.nextID), "stores length mismatch")

		return store, nil
	}

	existing, ok := ws.stores[cid].(*componentStore[T])
	assert.That(ok, "registered store type mismatch")

	return existing, nil
}

func lookupComponentStore[T any](ws *ecsState, name string) (*componentStore[T], error) {
	cid, err := ws.components.lookup(name, reflect.TypeFor[T]())
	if err != nil {
		return nil, err
	}

	store, ok := ws.stores[cid].(*componentStore[T])
	assert.That(ok, "registered store type mismatch")

	return store, nil
}

// RegisterComponent registers a component type before world startup and returns its typed
// Component[T] handle. Registering the same type again returns the same handle.
// Implementing Named is optional; when omitted, T's bare Go type name is used in snapshots and the
// debug UI (so renaming the Go type breaks restores of older snapshots unless Named is implemented).
//
// Plain Go slices ([]T), maps (map[K]V with string or integer keys), and pointers (*T) are allowed
// in components alongside immutable.Slice and immutable.Map, with two rules:
//   - Exclusive ownership: never share a mutable slice backing array, map, or pointer between two
//     components or entities (clone before attaching). Shared references alias live but restore as
//     independent copies; cardinaltest.TestWorld and RunDST detect aliasing automatically.
//   - Determinism: Go randomizes iteration order over plain maps. When iteration order affects
//     entity creation, events, or state transitions, sort keys with [slices.Sorted](maps.Keys(m)) or
//     use cardinal.Map (immutable.Map), which iterates in sorted key order.
//
// Nil and empty slices or maps encode differently (MessagePack nil vs an empty array or map) and
// each round-trips as itself, so compare them with len, not == nil, when state may come from a
// snapshot written by older code that never produced nil.
//
// A [time.Time] restores as the same instant in UTC, with no monotonic clock reading, whatever the
// host's time zone. Compare times with Equal, or store them in UTC (time.Now().UTC().Round(0)) so
// == and Hour() match before and after a restore.
//
// Registration panics if T or any stored field cannot be round-tripped in a snapshot (chan, func,
// [unsafe.Pointer], interfaces, non-string/int map keys, uintptr, complex, non-empty structs with
// no exported fields, recursive mutable pointer/slice/map cycles, broken custom codecs, or
// unexported embedded non-structs). It also panics on an unexported field anywhere in T that a
// snapshot would drop; export it, or tag it `msgpack:"-"` to accept that a restore resets it.
func (w *World) RegisterComponent[T any]() Component[T] {
	if w.started {
		panic(ErrWorldStarted)
	}

	name, err := typeName[T]()
	if err != nil {
		panic(eris.Wrapf(err, "failed to register component %T", *new(T)))
	}

	store, err := registerComponentStore[T](w.state, name)
	if err != nil {
		panic(eris.Wrapf(err, "failed to register component %T", *new(T)))
	}

	var zero T
	if err := w.debug.register(introspectComponent, name, zero); err != nil {
		panic(eris.Wrapf(err, "failed to register component %T to debug module", *new(T)))
	}

	return Component[T]{s: store}
}

// Component returns the typed handle for an already-registered component type T. It panics if T was
// not registered with RegisterComponent. This performs a registry lookup (allocating once), so
// capture handles during world setup or once per system rather than per entity.
func (w *World) Component[T any]() Component[T] {
	name, err := typeName[T]()
	if err != nil {
		panic(err)
	}

	store, err := lookupComponentStore[T](w.state, name)
	if err != nil {
		panic(err)
	}

	return Component[T]{s: store}
}
