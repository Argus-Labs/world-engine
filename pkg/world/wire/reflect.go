package wire

import (
	"fmt"
	"reflect"
	"strings"

	"github.com/argus-labs/world-engine/pkg/immutable"
	"github.com/argus-labs/world-engine/pkg/world"
)

// fixedTypeName is the name of the fixed-point type in the core's fixed package. The wire layer
// recognises the type by path and name so that it does not have to import the package.
const (
	fixedPkgSuffix = "/fixed"
	fixedTypeName  = "Fixed"
)

// CorePkgPath returns the import path of the cardinal package this build of the wire layer works
// with. `world gen` recognises world.Entity, world.Component and the rest by it.
func CorePkgPath() string {
	return reflect.TypeFor[world.Entity]().PkgPath()
}

// FixedPkgPath returns the import path of the package whose Fixed type is a wire primitive.
func FixedPkgPath() string {
	return CorePkgPath() + fixedPkgSuffix
}

// ImmutablePkgPath returns the import path of the package that defines List and Map.
func ImmutablePkgPath() string {
	return reflect.TypeFor[immutable.Slice[int]]().PkgPath()
}

// Reflect derives the schema of a shard from the types it registered, as [world.Shard.Schema]
// lists them. Signals are left out unless they are External: only those cross the shard's edge.
func Reflect(entries []world.SchemaEntry) (Schema, error) {
	schema, _, err := reflectDecls(entries, false)
	return schema, err
}

// reflectDecls describes the registered types and builds their schema. The returned declarations
// are in the order of entries, with signals that are not External left out.
func reflectDecls(entries []world.SchemaEntry, nameAnonymous bool) (Schema, []Decl, error) {
	d := newDescriber()
	decls := make([]Decl, 0, len(entries))

	for i := range entries {
		entry := &entries[i]

		kind, ok := entryKind(entry)
		if !ok {
			continue
		}

		if entry.Type == nil {
			return Schema{}, nil, fmt.Errorf("%w: %s has no Go type", ErrSchema, entry.Name)
		}

		decls = append(decls, Decl{
			Name:       entry.Name,
			Kind:       kind,
			Visibility: entryVisibility(entry),
			Type:       d.describe(entry.Type),
		})
	}

	schema, err := build(decls, nameAnonymous)
	if err != nil {
		return Schema{}, nil, err
	}

	return schema, decls, nil
}

// entryKind maps a core kind to a schema kind, and reports false for an entry the schema omits.
func entryKind(entry *world.SchemaEntry) (Kind, bool) {
	switch entry.Kind {
	case world.KindComponent:
		return KindComponent, true
	case world.KindSingleton:
		return KindSingleton, true
	case world.KindQueue:
		return KindQueue, true
	case world.KindOutbox:
		return KindOutbox, true
	case world.KindCommand:
		return KindCommand, true
	case world.KindEvent:
		return KindEvent, true
	case world.KindSignal:
		return KindSignal, entry.External
	}

	return "", false
}

// entryVisibility maps a core visibility to a schema one. Build refuses one it does not know.
func entryVisibility(entry *world.SchemaEntry) Visibility {
	switch entry.Visibility {
	case world.Private:
		return VisibilityPrivate
	case world.Public:
		return VisibilityPublic
	case world.Owner:
		return VisibilityOwner
	}

	return Visibility(entry.Visibility)
}

// describer builds one TypeDesc per Go type.
type describer struct {
	seen   map[reflect.Type]*TypeDesc
	entity reflect.Type
	fixed  string
}

func newDescriber() *describer {
	return &describer{
		seen:   make(map[reflect.Type]*TypeDesc),
		entity: reflect.TypeFor[world.Entity](),
		fixed:  FixedPkgPath(),
	}
}

func (d *describer) describe(t reflect.Type) *TypeDesc {
	if desc, ok := d.seen[t]; ok {
		return desc
	}

	desc := &TypeDesc{Kind: t.Kind(), PkgPath: t.PkgPath(), Go: t}
	// reflect gives a predeclared type such as uint8 its name; a description names declared
	// types only, which is what tells a byte from a named uint8.
	if desc.PkgPath != "" {
		desc.Name = t.Name()
		// reflect does not give a package's name, but a named type's String starts with it.
		desc.PkgName, _, _ = strings.Cut(t.String(), ".")
	}

	// Entered before its parts are described: a struct may hold itself through a List or a Map.
	d.seen[t] = desc

	switch {
	case t == d.entity:
		desc.Special = SpecialEntity
		return desc
	case t.Kind() == reflect.Int64 && t.Name() == fixedTypeName && t.PkgPath() == d.fixed:
		desc.Special = SpecialFixed
		return desc
	}

	switch t.Kind() { //nolint:exhaustive // scalars and unsupported kinds have no parts to describe
	case reflect.Array:
		desc.Len = t.Len()
		desc.Elem = d.describe(t.Elem())
	case reflect.Struct:
		d.describeStruct(desc, t)
	}

	return desc
}

func (d *describer) describeStruct(desc *TypeDesc, t reflect.Type) {
	// A List or Map is described by what it holds; its own name says nothing more.
	if elem, ok := immutable.SliceElem(t); ok {
		desc.Special, desc.PkgPath, desc.Name, desc.PkgName = SpecialList, "", "", ""
		desc.Elem = d.describe(elem)

		return
	}

	if key, value, ok := immutable.MapTypes(t); ok {
		desc.Special, desc.PkgPath, desc.Name, desc.PkgName = SpecialMap, "", "", ""
		desc.Key = d.describe(key)
		desc.Elem = d.describe(value)

		return
	}

	desc.Fields = make([]FieldDesc, 0, t.NumField())
	for f := range t.Fields() {
		desc.Fields = append(desc.Fields, FieldDesc{
			Name:     f.Name,
			Exported: f.IsExported(),
			Type:     d.describe(f.Type),
			Offset:   f.Offset,
		})
	}
}
