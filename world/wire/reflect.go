package wire

import (
	"fmt"
	"reflect"
	"strings"

	"github.com/argus-labs/world-engine/world"
)

// fixedTypeName is the name of the fixed-point type in the core's fixed package. The wire layer
// recognises the type by path and name so that it does not have to import the package.
const (
	fixedPkgSuffix = "/fixed"
	fixedTypeName  = "Fixed"
)

// CorePkgPath returns the import path of the world package this build of the wire layer works
// with. `world gen` recognises world.Entity and the registration functions by it.
func CorePkgPath() string {
	return reflect.TypeFor[world.Entity]().PkgPath()
}

// FixedPkgPath returns the import path of the package whose Fixed type is a wire primitive.
func FixedPkgPath() string {
	return CorePkgPath() + fixedPkgSuffix
}

// Reflect derives the schema of a shard from the types it registered, as [world.World.Schema]
// lists them, and the names of the snapshotters it registered.
func Reflect(entries []world.SchemaEntry, snapshotters ...string) (Schema, error) {
	schema, _, err := reflectDecls(entries, snapshotters)
	return schema, err
}

// reflectDecls describes the registered types and builds their schema. The returned declarations
// are in the order of entries, followed by the snapshotters.
func reflectDecls(entries []world.SchemaEntry, snapshotters []string) (Schema, []Decl, error) {
	d := newDescriber()
	decls := make([]Decl, 0, len(entries)+len(snapshotters))

	for i := range entries {
		entry := &entries[i]

		kind, ok := entryKind(entry.Kind)
		if !ok {
			return Schema{}, nil, fmt.Errorf("%w: %s has kind %q", ErrSchema, entry.Name, entry.Kind)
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

	for _, name := range snapshotters {
		decls = append(decls, Decl{Name: name, Kind: KindSnapshotter})
	}

	schema, err := Build(decls)
	if err != nil {
		return Schema{}, nil, err
	}

	return schema, decls, nil
}

// entryKind maps a core kind to a schema kind.
func entryKind(k world.Kind) (Kind, bool) {
	switch kind := Kind(k); kind {
	case KindTable, KindVar, KindTimers, KindOutbox, KindCommand, KindInput, KindEvent:
		return kind, true
	case KindSnapshotter, KindStruct:
	}

	return "", false
}

// entryVisibility maps a core visibility to a schema one. Build refuses one it does not know.
// Only tables and vars have one.
func entryVisibility(entry *world.SchemaEntry) Visibility {
	if !Kind(entry.Kind).HasVisibility() {
		return VisibilityPrivate
	}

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

	// Entered before its parts are described: a struct may hold itself through a slice or a map.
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
	case reflect.Slice:
		desc.Elem = d.describe(t.Elem())
	case reflect.Map:
		desc.Key = d.describe(t.Key())
		desc.Elem = d.describe(t.Elem())
	case reflect.Struct:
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

	return desc
}
