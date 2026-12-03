package cardinal

import (
	"reflect"
	"slices"

	"github.com/rotisserie/eris"
)

// Bundle attaches one or more components to an entity in World.Spawn or World.Apply.
// Obtain a Bundle from Component[T].With(value) or combine multiple bundles with BundleOf.
type Bundle interface {
	apply(w *World, eid EntityID)
}

type componentBundle[T any] struct {
	c   Component[T]
	val T
}

func (b componentBundle[T]) apply(w *World, eid EntityID) {
	if b.c.s == nil {
		panicZeroHandle[T]("Component")
	}

	if b.c.s.ws != w.state {
		panic(eris.Errorf("cardinal: Bundle component %s belongs to a different world", b.c.s.name))
	}

	val := b.val
	if b.c.s.hasMutableRefs {
		val = cloneValue(val)
	}

	b.c.Set(eid, val)
}

// cloneValue returns val with its own copy of every plain slice, map, and pointer it holds. It is
// a separate function so that val escapes to the heap only for types that need the copy.
func cloneValue[T any](val T) T {
	cloneRefs(reflect.ValueOf(&val).Elem())
	return val
}

// With returns a Bundle that attaches val to an entity in World.Spawn or World.Apply.
// Panics if c is a zero Component handle.
//
// Each Spawn or Apply attaches its own copy of val, including copies of its plain slices, maps,
// and pointers, so the Bundle can be reused as a prefab without entities sharing them.
func (c Component[T]) With(val T) Bundle {
	if c.s == nil {
		panicZeroHandle[T]("Component")
	}

	return componentBundle[T]{c: c, val: val}
}

type bundleList []Bundle

func (bl bundleList) apply(w *World, eid EntityID) {
	for _, b := range bl {
		if b == nil {
			continue
		}

		b.apply(w, eid)
	}
}

// BundleOf combines multiple Bundles into a single reusable Bundle (for example, an entity prefab).
// Nil entries are ignored so callers can include optional components cleanly. Each entity spawned
// from it gets its own copy of every component value; see Component.With.
func BundleOf(bundles ...Bundle) Bundle {
	return bundleList(slices.Clone(bundles))
}

// Spawn creates a new live entity and attaches every non-nil Bundle to it in order.
// If attaching any bundle panics (for example, a handle from a different world), the partially
// created entity is destroyed before the panic propagates.
func (w *World) Spawn(bundles ...Bundle) EntityID {
	eid := w.Create()
	ok := false

	defer func() {
		if !ok {
			w.Destroy(eid)
		}
	}()

	for _, b := range bundles {
		if b == nil {
			continue
		}

		b.apply(w, eid)
	}

	ok = true

	return eid
}

// Apply attaches every non-nil Bundle to an existing live entity eid in order.
// It panics if eid is not alive or if any bundle belongs to a different world.
func (w *World) Apply(eid EntityID, bundles ...Bundle) {
	if !w.Alive(eid) {
		panic(eris.Wrapf(errEntityNotFound, "entity %v", eid))
	}

	for _, b := range bundles {
		if b == nil {
			continue
		}

		b.apply(w, eid)
	}
}
