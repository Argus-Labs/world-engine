package journal

import (
	"slices"

	"github.com/argus-labs/world-engine/pkg/next/cardinal/wire"
)

// unboundedTypes returns the wire names of the types whose values can nest without limit.
//
// A wire type holds other types through its fields, and a field can only hold a struct, or a
// list, array or map of things that end in one. How deep a value of a type nests is therefore
// decided by the type's declaration, and is a handful of levels, unless a type that holds itself
// can be reached from it: a struct with a List of its own type, two structs that hold Lists or
// Maps of each other, or any type with such a struct somewhere inside it. A value of such a type
// is as deep as whoever built it made it, and the wire decoder gives up at [wire.MaxDepth].
//
// The types are a lock's: the one the journal's catalog was bound to.
func unboundedTypes(types []wire.Type) map[string]bool {
	holds := make(map[string][]string, len(types))

	for i := range types {
		t := &types[i]

		for f := range t.Fields {
			holds[t.Name] = appendStructs(holds[t.Name], &t.Fields[f].Type)
		}
	}

	// reach[name] is every type a value of the type can hold, at any depth.
	reach := make(map[string]map[string]bool, len(types))

	for i := range types {
		name := types[i].Name
		seen := map[string]bool{}
		todo := slices.Clone(holds[name])

		for len(todo) > 0 {
			next := todo[len(todo)-1]
			todo = todo[:len(todo)-1]

			if !seen[next] {
				seen[next] = true
				todo = append(todo, holds[next]...)
			}
		}

		reach[name] = seen
	}

	unbounded := map[string]bool{}

	for name, held := range reach {
		if held[name] {
			unbounded[name] = true

			continue
		}

		for other := range held {
			if reach[other][other] {
				unbounded[name] = true

				break
			}
		}
	}

	return unbounded
}

// appendStructs appends the wire names of the structs a field of type ref holds.
func appendStructs(names []string, ref *wire.TypeRef) []string {
	if ref == nil {
		return names
	}

	if ref.Kind == wire.RefStruct {
		return append(names, ref.Name)
	}

	return appendStructs(appendStructs(names, ref.Key), ref.Elem)
}
