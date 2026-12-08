package replica

import (
	"slices"

	"github.com/argus-labs/world-engine/pkg/next/cardinal"
)

// Interest decides which entities a viewer's Public rows and entity-routed events cover. Owner
// rows, To events and replies do not go through it: they follow the identity.
//
// A set names root entities. An entity is in a viewer's interest when the root of its parent
// chain is in the set, so a child always travels with its root: a provider that goes by position
// only has to place the entities that have one.
type Interest interface {
	// Visible returns the roots viewer can see in the shard's current state. The builder calls it
	// when a session connects and once per session after every tick, and copies what it needs
	// before the next call, so an implementation may hand out the same storage every time.
	Visible(viewer cardinal.Identity) EntitySet
}

// Everything is the interest of a viewer who sees the whole shard. Sessions that use it share one
// encoding of every tick's public changes.
type Everything struct{}

// Visible implements Interest.
func (Everything) Visible(cardinal.Identity) EntitySet {
	return AllEntities()
}

// EntitySet is a set of root entities, or all of them. The zero value is the empty set.
//
// A set built with Add stores one generation per entity index, so its size follows the highest
// index added, and adding an entity replaces any other generation of the same index. A set is
// read and written through a pointer: keep the value Visible returned in a variable.
type EntitySet struct {
	all  bool
	gens []uint32
}

// AllEntities returns the set that holds every entity.
func AllEntities() EntitySet {
	return EntitySet{all: true}
}

// Add puts e in the set. Adding the zero Entity does nothing.
func (s *EntitySet) Add(e cardinal.Entity) {
	if e.IsZero() {
		return
	}

	idx := int(e.Index())
	if idx >= len(s.gens) {
		s.gens = slices.Grow(s.gens, idx+1-len(s.gens))[:idx+1]
	}

	s.gens[idx] = e.Generation()
}

// Remove takes e out of the set.
func (s *EntitySet) Remove(e cardinal.Entity) {
	if idx := int(e.Index()); idx < len(s.gens) && s.gens[idx] == e.Generation() {
		s.gens[idx] = 0
	}
}

// Clear empties the set and keeps its storage.
func (s *EntitySet) Clear() {
	s.all = false

	clear(s.gens)
	s.gens = s.gens[:0]
}

// Has reports whether e is in the set.
func (s *EntitySet) Has(e cardinal.Entity) bool {
	if s.all {
		return !e.IsZero()
	}

	idx := int(e.Index())

	return idx < len(s.gens) && s.gens[idx] == e.Generation() && !e.IsZero()
}

// IsAll reports whether the set holds every entity.
func (s *EntitySet) IsAll() bool {
	return s.all
}

// copyFrom makes s a copy of o that shares nothing with it.
func (s *EntitySet) copyFrom(o EntitySet) {
	s.all = o.all
	s.gens = append(s.gens[:0], o.gens...)
}

// same reports whether s and o hold the same entities.
func (s *EntitySet) same(o *EntitySet) bool {
	if s.all != o.all {
		return false
	}

	short, long := s.gens, o.gens
	if len(short) > len(long) {
		short, long = long, short
	}

	if !slices.Equal(short, long[:len(short)]) {
		return false
	}

	for _, g := range long[len(short):] {
		if g != 0 {
			return false
		}
	}

	return true
}
