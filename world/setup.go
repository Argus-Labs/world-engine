package world

import (
	"fmt"
	"iter"
	"reflect"
	"slices"
)

// The functions in this file read and edit a world from outside a tick. They are for tests,
// tools and one-off bootstrap code; a game builds its genesis state with Init systems.
//
// An edit takes effect at once, through the same commit path a tick uses, so the digest stays
// right and a destroyed entity's slot is freed immediately. An edit is not an input: it is in no
// ChangeSet, a journal does not see it, and a mirror learns of it only from a new baseline.

// Spawn creates an entity owned by owner and gives it the listed component values.
func (s *World) Spawn(owner Identity, components ...any) (Entity, error) {
	return s.spawnWith(owner, 0, false, components)
}

// SpawnChild creates a child of parent, with parent's owner, and gives it the listed component
// values. It fails with ErrInvalidEntity when parent is not alive.
func (s *World) SpawnChild(parent Entity, components ...any) (Entity, error) {
	return s.spawnWith("", parent, true, components)
}

func (s *World) spawnWith(owner Identity, parent Entity, child bool, components []any) (Entity, error) {
	if err := s.initialize(); err != nil {
		return 0, err
	}

	s.enter()
	defer s.leave()

	if child && !s.ents.alive(parent) {
		return 0, fmt.Errorf("%w: parent %s", ErrInvalidEntity, parent)
	}

	// Resolve every table first, so a bad component leaves no entity behind.
	tables := make([]anyTable, len(components))

	for i, comp := range components {
		tbl, ok := s.tablesByType[reflect.TypeOf(comp)]
		if !ok {
			return 0, fmt.Errorf("%w: %T", ErrUnregisteredComponent, comp)
		}

		tables[i] = tbl
	}

	var e Entity
	if child {
		e = s.ents.spawnChild(parent)
	} else {
		e = s.ents.spawn(owner)
	}

	for i, comp := range components {
		if err := tables[i].setAny(e, comp); err != nil {
			s.abort()
			return 0, err
		}
	}

	s.commitSetup()

	return e, nil
}

// Destroy removes e and every descendant of e with every row they hold, and frees their slots.
func (s *World) Destroy(e Entity) {
	s.enter()
	defer s.leave()

	s.ents.destroy(e)
	s.commitSetup()
}

// Alive reports whether e is a live entity.
func (s *World) Alive(e Entity) bool {
	s.ready()
	return s.ents.alive(e)
}

// Owner returns e's owner, or "" if e is not alive.
func (s *World) Owner(e Entity) Identity {
	s.ready()
	return s.ents.owner(e)
}

// Parent returns the entity e was spawned as a child of, or zero if e is a root or is not alive.
func (s *World) Parent(e Entity) Entity {
	s.ready()
	return s.ents.parent(e)
}

// Children yields e's live children in spawn order.
func (s *World) Children(e Entity) iter.Seq[Entity] {
	s.ready()
	return s.ents.children(e)
}

// OwnedBy yields the live entities id owns, children included, in spawn order.
func (s *World) OwnedBy(id Identity) iter.Seq[Entity] {
	s.ready()
	return s.ents.ownedBy(id)
}

// Get reads e's row of component T.
func Get[T any](s *World, e Entity) (T, bool) {
	s.ready()

	tbl, err := lookupTable[T](s)
	if err != nil {
		var zero T
		return zero, false
	}

	return tbl.get(e)
}

// Has reports whether e has a row of component T.
func Has[T any](s *World, e Entity) bool {
	s.ready()

	tbl, err := lookupTable[T](s)

	return err == nil && tbl.find(e) >= 0
}

// Set inserts or replaces e's row of component T. Calling Set inside a running system or tick
// panics immediately, before component type or entity validation.
func Set[T any](s *World, e Entity, v T) error {
	if err := s.initialize(); err != nil {
		return err
	}

	s.enter()
	defer s.leave()

	tbl, err := lookupTable[T](s)
	if err != nil {
		return fmt.Errorf("%w: %s", ErrUnregisteredComponent, reflect.TypeFor[T]().String())
	}

	if !s.ents.alive(e) {
		return ErrInvalidEntity
	}

	tbl.set(e, v)
	s.commitSetup()

	return nil
}

// Delete removes e's row of component T, if it has one. Calling Delete inside a running system or
// tick panics immediately, before component type validation.
func Delete[T any](s *World, e Entity) error {
	if err := s.initialize(); err != nil {
		return err
	}

	s.enter()
	defer s.leave()

	tbl, err := lookupTable[T](s)
	if err != nil {
		return fmt.Errorf("%w: %s", ErrUnregisteredComponent, reflect.TypeFor[T]().String())
	}

	tbl.del(e)
	s.commitSetup()

	return nil
}

// GetSingleton reads singleton T.
func GetSingleton[T any](s *World) (T, bool) {
	s.ready()

	cell, err := lookupSingleton[T](s)
	if err != nil {
		var zero T
		return zero, false
	}

	return cell.val, true
}

// SetSingleton replaces singleton T. Calling SetSingleton inside a running system or tick panics
// immediately, before singleton type validation.
func SetSingleton[T any](s *World, v T) error {
	if err := s.initialize(); err != nil {
		return err
	}

	s.enter()
	defer s.leave()

	cell, err := lookupSingleton[T](s)
	if err != nil {
		return fmt.Errorf("%w: %s", ErrUnregisteredSingleton, reflect.TypeFor[T]().String())
	}

	*cell.mut() = v

	s.commitSetup()

	return nil
}

// PushQueue appends v at the back of queue T. Calling PushQueue inside a running system or tick
// panics immediately, before queue type validation.
func PushQueue[T any](s *World, v T) error {
	if err := s.initialize(); err != nil {
		return err
	}

	s.enter()
	defer s.leave()

	q, err := lookupQueue[T](s)
	if err != nil {
		return fmt.Errorf("%w: %s", ErrUnregisteredQueue, reflect.TypeFor[T]().String())
	}

	q.items = append(q.items, v)

	s.commitSetup()

	return nil
}

// QueueItems returns a copy of what queue T holds, front first, or nil when T is not a registered
// queue.
func QueueItems[T any](s *World) []T {
	s.ready()

	q, err := lookupQueue[T](s)
	if err != nil {
		return nil
	}

	return slices.Clone(q.items[q.head:])
}
