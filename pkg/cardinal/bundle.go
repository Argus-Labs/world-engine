package cardinal

import (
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

	b.c.Set(eid, b.val)
}

// With returns a Bundle that attaches val to an entity in World.Spawn or World.Apply.
// Panics if c is a zero Component handle.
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
// Nil entries are ignored so callers can include optional components cleanly.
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
