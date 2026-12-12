package cardinal

import (
	"fmt"
	"reflect"
)

// The functions in this file read and edit a shard from outside a tick. They are for tests,
// tools and one-off bootstrap code; a game builds its genesis state with Init systems.
//
// An edit takes effect at once, through the same commit path a tick uses, so the digest stays
// right and a destroyed entity's slot is freed immediately. An edit is not an input: it is in no
// ChangeSet, a journal does not see it, and a replica learns of it only from a new baseline.

// Spawn creates an entity owned by owner and gives it the listed component values.
func (s *Shard) Spawn(owner Identity, components ...any) (Entity, error) {
	s.enter()
	defer s.leave()

	// Resolve every table first, so a bad component leaves no entity behind.
	tables := make([]anyTable, len(components))

	for i, comp := range components {
		tbl, ok := s.tablesByType[reflect.TypeOf(comp)]
		if !ok {
			return 0, fmt.Errorf("%w: %T", ErrUnregisteredComponent, comp)
		}

		tables[i] = tbl
	}

	e := s.ents.spawn(owner)
	for i, comp := range components {
		if err := tables[i].setAny(e, comp); err != nil {
			s.abort()
			return 0, err
		}
	}

	s.commitSetup()

	return e, nil
}

// Destroy removes e and every row it holds, and frees its slot.
func (s *Shard) Destroy(e Entity) {
	s.enter()
	defer s.leave()

	s.ents.destroy(e)
	s.commitSetup()
}

// Alive reports whether e is a live entity.
func (s *Shard) Alive(e Entity) bool {
	return s.ents.alive(e)
}

// Owner returns e's owner, or "" if e is not alive.
func (s *Shard) Owner(e Entity) Identity {
	return s.ents.owner(e)
}

// Get reads e's row of component T.
func Get[T any](s *Shard, e Entity) (T, bool) {
	tbl, err := lookupTable[T](s)
	if err != nil {
		var zero T
		return zero, false
	}

	return tbl.get(e)
}

// Has reports whether e has a row of component T.
func Has[T any](s *Shard, e Entity) bool {
	tbl, err := lookupTable[T](s)
	return err == nil && tbl.find(e) >= 0
}

// Set inserts or replaces e's row of component T.
func Set[T any](s *Shard, e Entity, v T) error {
	tbl, err := lookupTable[T](s)
	if err != nil {
		return fmt.Errorf("%w: %s", ErrUnregisteredComponent, reflect.TypeFor[T]().String())
	}

	if !s.ents.alive(e) {
		return ErrInvalidEntity
	}

	s.enter()
	defer s.leave()

	tbl.set(e, v)
	s.commitSetup()

	return nil
}

// Delete removes e's row of component T, if it has one.
func Delete[T any](s *Shard, e Entity) error {
	tbl, err := lookupTable[T](s)
	if err != nil {
		return fmt.Errorf("%w: %s", ErrUnregisteredComponent, reflect.TypeFor[T]().String())
	}

	s.enter()
	defer s.leave()

	tbl.del(e)
	s.commitSetup()

	return nil
}

// GetSingleton reads singleton T.
func GetSingleton[T any](s *Shard) (T, bool) {
	cell, err := lookupSingleton[T](s)
	if err != nil {
		var zero T
		return zero, false
	}

	return cell.val, true
}

// SetSingleton replaces singleton T.
func SetSingleton[T any](s *Shard, v T) error {
	cell, err := lookupSingleton[T](s)
	if err != nil {
		return fmt.Errorf("%w: %s", ErrUnregisteredSingleton, reflect.TypeFor[T]().String())
	}

	s.enter()
	defer s.leave()

	*cell.mut() = v

	s.commitSetup()

	return nil
}
