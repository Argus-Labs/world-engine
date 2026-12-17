package world

import (
	"fmt"
	"reflect"
)

// Derived is a cache derived from tables that is too costly to rebuild every tick: a physics
// world, a spatial index, a navigation mesh. It is not state. It is in no view, checkpoint,
// snapshot or digest, so nothing it holds may outlive the tables it was built from, and a world
// restored from a snapshot starts without it.
//
// That only works if a restored world goes on to compute what the original computed, and a cache
// that has run for a thousand ticks is rarely bit-for-bit the cache rebuilt from tables: a solver
// keeps warm-start impulses and sleep timers, a tree keeps the shape its history gave it. So the
// world makes losing the cache part of history instead of an accident of recovery. It calls
// Invalidate:
//
//   - when the host calls [World.InvalidateResources], which it does on every tick it takes a
//     snapshot of, in the live run as well as in a replay;
//   - when a tick aborts, which the journal records so a replay invalidates at the same tick;
//   - when a tick commits a [Reset];
//   - on [World.Load] and [World.Restore];
//   - when a command is rejected that the resource was first built inside of, whatever the command
//     wrote: the resource may hold writes the rejection undoes, and even when it holds none, a
//     world that never got the command would not have built it then. A resource that was built
//     when the command started is kept.
//
// Then the live run and a run restored from any snapshot lose the cache at the same ticks, and
// from each of those ticks on they compute the same thing.
//
// The contract for an implementation:
//
//   - Invalidate drops everything derived. It runs between systems, between ticks or between two
//     commands of one [Cmds.Each], never while a system is using the resource. It must not read
//     tables.
//   - Built reports whether there is anything to drop. The world asks when each command of a
//     system that holds the resource starts, and again when one is rejected.
//   - After Invalidate, the first system to use the resource rebuilds it from tables alone, into
//     a brand-new instance of whatever it wraps. Reusing the old instance, even emptied, is not
//     equivalent: what it has allocated and freed shows in what it computes next.
//   - The rebuild is a function of table state and nothing else: it visits entities in an order
//     the tables define (entity ID, or a table's row order), and reads nothing from the instance
//     it replaces.
//   - The rebuild happens at a fixed point in the tick, so the first use after an invalidation is
//     at the same place in the schedule in the live run and in a replay.
type Derived interface {
	Invalidate()
	// Built reports whether the resource holds something derived: it is false from an Invalidate
	// until the rebuild that follows it.
	Built() bool
}

// Resource declares a derived resource: a value built from tables and kept between ticks, which
// the world may tell to forget what it holds at any tick boundary, and when a command that built
// it is rejected. newR is called once, when the world is built; R is usually a pointer type. See
// [Derived] for what an implementation owes.
//
// Each resource in a module must have a distinct short type name (ignoring a leading pointer
// indirection); registering two distinct resource types with the same short name in one module
// returns [ErrDuplicateType].
func Resource[R Derived](newR func() R) Part {
	if newR == nil {
		return resourcePart[R]{}
	}

	return resourcePart[R]{newR: func() (R, error) { return newR(), nil }}
}

// ResourceWithError declares a derived resource whose constructor validates configuration and may
// fail during world initialization. A non-nil error returned by newR fails [New] and
// [NewWithOptions] with that error. See [Resource] for uniqueness rules and [Derived] for the
// invalidation contract.
func ResourceWithError[R Derived](newR func() (R, error)) Part {
	return resourcePart[R]{newR: newR}
}

// resource is one registered derived resource.
type resource struct {
	name  string
	typ   reflect.Type
	value Derived
}

type resourcePart[R Derived] struct {
	newR func() (R, error)
}

func (resourcePart[R]) part() {}

func (p resourcePart[R]) install(b *worldBuilder, module moduleRef, _ *StageName) error {
	goType := reflect.TypeFor[R]()
	name := module.name + "." + resourceName(goType)

	if p.newR == nil {
		return fmt.Errorf("%w: resource %s has no constructor", ErrInvalidType, name)
	}

	s := b.world
	if _, dup := s.resourcesByType[goType]; dup {
		return fmt.Errorf("%w: resource %s", ErrDuplicateType, goType.String())
	}

	for _, existing := range s.resources {
		if existing.name == name {
			return fmt.Errorf("%w: resource name %s already claimed by %s",
				ErrDuplicateType, name, existing.typ.String())
		}
	}

	value, err := p.newR()
	if err != nil {
		return fmt.Errorf("world: construct resource %s: %w", name, err)
	}

	if v := reflect.ValueOf(value); !v.IsValid() || (v.Kind() == reflect.Pointer && v.IsNil()) {
		return fmt.Errorf("%w: the constructor of resource %s returned nil", ErrInvalidType, name)
	}

	res := &resource{name: name, typ: goType, value: value}
	s.resources = append(s.resources, res)
	s.resourcesByType[goType] = res

	return nil
}

// resourceName is the type's name, without the star of a pointer type.
func resourceName(t reflect.Type) string {
	if t.Kind() == reflect.Pointer {
		t = t.Elem()
	}

	if t.Name() == "" {
		return t.String()
	}

	return t.Name()
}

// Res is a system's access to a derived resource. A module usually wraps it in a handle of its
// own that exposes queries rather than the resource itself.
type Res[R Derived] struct {
	value R
}

// Get returns the resource: the one instance the world holds, shared by every system that holds
// Res[R].
func (r Res[R]) Get() R {
	return r.value
}

func (Res[R]) bindField(b *systemBinder, field reflect.Value) error {
	res, err := lookupByType[R, *resource](b.world.resourcesByType, "resource")
	if err != nil {
		return err
	}

	value, ok := res.value.(R)
	if !ok {
		return fmt.Errorf("%w: resource %s type mismatch", ErrInvalidType, reflect.TypeFor[R]().String())
	}

	b.access.resources = addName(b.access.resources, res.name)
	b.addResource(res)

	field.Set(reflect.ValueOf(Res[R]{value: value}))

	return nil
}

// InvalidateResources tells every derived resource to forget what it holds, so that each is
// rebuilt from tables the next time a system uses it. A host calls it on every tick it snapshots,
// and a replay calls it at the same ticks: see [Derived].
func (s *World) InvalidateResources() {
	s.enter()
	defer s.leave()

	s.invalidateResources()
}

func (s *World) invalidateResources() {
	for _, res := range s.resources {
		res.value.Invalidate()
	}
}
