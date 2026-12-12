// Package replicatest is the reference a replication test compares a client mirror with. Visible
// reads straight from a shard what a viewer is entitled to see, by the rules package replica
// documents and with none of its code, and Held reads what a mirror holds, in the same form.
package replicatest

import (
	"bytes"
	"cmp"
	"fmt"
	"slices"

	"github.com/argus-labs/world-engine/pkg/next/cardinal"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/replica"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/wire"
)

// Key names one row: a table, by its type ID, and an entity.
type Key struct {
	Type   uint32
	Entity cardinal.Entity
}

// State is a set of rows and singleton values, each in its wire encoding. Two values of a type
// are the same exactly when their encodings are.
type State struct {
	Rows       map[Key][]byte
	Singletons map[uint32][]byte
}

// Visible returns what viewer is entitled to see of the state shard has committed, with interest
// as the set of roots its interest holds:
//   - every row of a Public table whose entity's root is in interest;
//   - every row of an Owner table whose entity viewer owns;
//   - every Public singleton.
//
// It panics when the catalog was not bound to the shard.
func Visible(shard *cardinal.Shard, catalog *wire.Catalog, viewer cardinal.Identity, interest replica.EntitySet) State {
	view := shard.View()
	state := State{Rows: map[Key][]byte{}, Singletons: map[uint32][]byte{}}

	for i := range view.Tables() {
		table := view.Table(i)
		entry := bound(catalog, table.Entry())

		for j := range table.Len() {
			e, ptr := table.Row(j)
			if entitled(view, table.Entry().Visibility, e, viewer, &interest) {
				state.Rows[Key{Type: entry.ID, Entity: e}] = entry.Codec.Append(nil, ptr)
			}
		}
	}

	for i := range view.Singletons() {
		schema, ptr := view.Singleton(i)
		if schema.Visibility == cardinal.Public {
			entry := bound(catalog, schema)
			state.Singletons[entry.ID] = entry.Codec.Append(nil, ptr)
		}
	}

	return state
}

func bound(catalog *wire.Catalog, schema *cardinal.SchemaEntry) *wire.Entry {
	entry, ok := catalog.ByType(schema.Type)
	if !ok {
		panic("replicatest: the catalog has no type " + schema.Name)
	}

	return entry
}

func entitled(
	view cardinal.StateView,
	visibility cardinal.Visibility,
	e cardinal.Entity,
	viewer cardinal.Identity,
	interest *replica.EntitySet,
) bool {
	switch visibility {
	case cardinal.Public:
		return interest.Has(Root(view, e))
	case cardinal.Owner:
		return viewer != "" && view.EntitySlot(int(e.Index())).Owner == viewer
	case cardinal.Private:
		return false
	default:
		return false
	}
}

// Root returns the entity at the top of e's parent chain, which is e itself when it has no
// parent. e must be alive.
func Root(view cardinal.StateView, e cardinal.Entity) cardinal.Entity {
	for {
		parent := view.EntitySlot(int(e.Index())).Parent
		if parent.IsZero() {
			return e
		}

		e = parent
	}
}

// Held returns what a mirror holds: every row of every table and the value of every singleton of
// the catalog. A singleton no message has set is held as its zero value.
func Held(m *replica.Mirror, catalog *wire.Catalog) State {
	state := State{Rows: map[Key][]byte{}, Singletons: map[uint32][]byte{}}

	for i := range catalog.Entries() {
		entry := &catalog.Entries()[i]

		switch entry.Kind {
		case wire.KindComponent:
			for e, ptr := range m.Rows(entry.ID) {
				state.Rows[Key{Type: entry.ID, Entity: e}] = entry.Codec.Append(nil, ptr)
			}
		case wire.KindSingleton:
			state.Singletons[entry.ID] = entry.Codec.Append(nil, m.Singleton(entry.ID))
		case wire.KindQueue, wire.KindOutbox, wire.KindCommand, wire.KindEvent, wire.KindSignal, wire.KindStruct:
		}
	}

	return state
}

// Diff lists how got differs from want, one line per row or singleton, or returns nil when they
// are the same. A singleton that want does not list must hold its zero value in got, which is
// what a client holds of a singleton it was never sent.
func Diff(catalog *wire.Catalog, want, got State) []string {
	var out []string

	name := func(id uint32) string {
		if entry, ok := catalog.ByID(id); ok {
			return entry.Name
		}

		return fmt.Sprintf("type %d", id)
	}

	keys := make([]Key, 0, len(want.Rows)+len(got.Rows))
	for key := range want.Rows {
		keys = append(keys, key)
	}

	for key := range got.Rows {
		if _, ok := want.Rows[key]; !ok {
			keys = append(keys, key)
		}
	}

	slices.SortFunc(keys, func(a, b Key) int {
		return cmp.Or(cmp.Compare(a.Type, b.Type), cmp.Compare(a.Entity, b.Entity))
	})

	for _, key := range keys {
		w, inWant := want.Rows[key]
		g, inGot := got.Rows[key]

		switch {
		case !inGot:
			out = append(out, fmt.Sprintf("%s %s: missing", name(key.Type), key.Entity))
		case !inWant:
			out = append(out, fmt.Sprintf("%s %s: held but not visible", name(key.Type), key.Entity))
		case !bytes.Equal(w, g):
			out = append(out, fmt.Sprintf("%s %s: holds %x, want %x", name(key.Type), key.Entity, g, w))
		}
	}

	ids := make([]uint32, 0, len(got.Singletons))
	for id := range got.Singletons {
		ids = append(ids, id)
	}

	slices.Sort(ids)

	for _, id := range ids {
		// The zero value of every type encodes to no bytes.
		if w, g := want.Singletons[id], got.Singletons[id]; !bytes.Equal(w, g) {
			out = append(out, fmt.Sprintf("singleton %s: holds %x, want %x", name(id), g, w))
		}
	}

	return out
}
