package wire

import (
	"fmt"
	"reflect"
	"slices"
	"strings"
)

// Special marks a Go type the wire layer does not treat by its kind.
type Special uint8

// Special types.
const (
	NotSpecial Special = iota
	// SpecialEntity is world.Entity.
	SpecialEntity
	// SpecialFixed is fixed.Fixed.
	SpecialFixed
)

// TypeDesc describes a Go type in the terms the wire layer needs, whoever read the type: [Reflect]
// builds descriptions from reflection, and `world gen` builds the same ones from source. [Build]
// turns either into a [Schema], so the two always agree.
//
// One Go type has one TypeDesc: a description is shared by every place that uses the type, and a
// type that holds itself through a slice or a map points back at its own description.
type TypeDesc struct {
	// Kind is the kind of the Go type's underlying type.
	Kind    reflect.Kind
	Special Special
	// PkgPath and Name identify a named type. Both are empty for an unnamed one. A wire name never
	// depends on them: see [Build].
	PkgPath string
	Name    string
	// PkgName is the name of the package a named type is declared in, as its package clause has
	// it, for code generators that qualify the type.
	PkgName string
	// Len is an array's length.
	Len int
	// Key is a map's key type.
	Key *TypeDesc
	// Elem is the element type of a slice or array, or a map's value type.
	Elem *TypeDesc
	// Fields are a struct's fields in declaration order.
	Fields []FieldDesc
	// Go is the type the description was read from, when it was read by reflection.
	Go reflect.Type
}

// FieldDesc is one field of a struct.
type FieldDesc struct {
	Name     string
	Exported bool
	Type     *TypeDesc
	// Offset is the field's offset in the struct, when the type was read by reflection.
	Offset uintptr
}

// Decl is one registered type: its wire name, its kind, its visibility and its Go type.
type Decl struct {
	// Name is the wire name it was registered under, such as "player.State".
	Name string
	Kind Kind
	// Visibility is that of a table or var, and zero for every other kind.
	Visibility Visibility
	// Type is nil for a snapshotter, and set for every other kind.
	Type *TypeDesc
}

// valueField is the name of the single field of a registered type that is not a struct, such as
// `type Score int` or `[]Item`. On the wire it is a message whose field 1 holds the value.
const valueField = "Value"

// Build derives the schema of a set of registered types. The schema carries no type IDs or field
// numbers: a lock assigns those.
//
// A registered type is named by the wire name it was registered under. A struct that registered
// types hold is named by where it is held, never by its Go package or type name, so that moving
// or renaming Go code does not rename it: the struct in field Pos of "player.State" is
// "player.State.Pos", whether Pos is a struct, a slice, an array or a map of them. A struct that
// was itself registered keeps its registered name wherever it is held, and a struct that holds
// itself, through a slice or a map, names the place it was first reached.
//
// One Go type is one wire name: the same struct held in two places is two schema types of the same
// shape, each numbered on its own.
func Build(decls []Decl) (Schema, error) {
	schema, _, err := BuildDescs(decls)
	return schema, err
}

// BuildDescs is Build, also returning the description of every struct type in the schema, keyed
// by its wire name: the Go type behind each message, for code generators.
func BuildDescs(decls []Decl) (Schema, map[string]*TypeDesc, error) {
	b := &schemaBuilder{
		types:      make(map[string]*Type),
		owners:     make(map[string]*TypeDesc),
		registered: make(map[any]string),
		descs:      make(map[string]*TypeDesc),
	}

	// Registered names first, so that a registered struct held by another type keeps its name.
	for _, decl := range decls {
		if err := b.claim(decl); err != nil {
			return Schema{}, nil, err
		}
	}

	for _, decl := range decls {
		if err := b.declare(decl); err != nil {
			return Schema{}, nil, err
		}
	}

	schema := Schema{Types: make([]Type, 0, len(b.types))}
	for _, t := range b.types {
		schema.Types = append(schema.Types, *t)
	}

	slices.SortFunc(schema.Types, func(x, y Type) int { return strings.Compare(x.Name, y.Name) })

	return schema, b.descs, nil
}

type schemaBuilder struct {
	types map[string]*Type
	// owners records which Go type holds each wire name, to catch two types that would share one.
	owners map[string]*TypeDesc
	// registered maps a registered Go type, by descKey, to its wire name.
	registered map[any]string
	// descs maps the wire name of every struct type to its description.
	descs map[string]*TypeDesc
}

// ancestor is a struct on the path from a registered type to the struct being described.
type ancestor struct {
	key  any
	name string
}

// descKey identifies the Go type a description is of: a named type by its path and name, so that
// descriptions read from source that do not share pointers still match, and an unnamed one by
// its description.
func descKey(d *TypeDesc) any {
	if d.Name != "" {
		return d.PkgPath + "." + d.Name
	}

	return d
}

func (b *schemaBuilder) claim(decl Decl) error {
	switch {
	case !decl.Kind.Registered():
		return fmt.Errorf("%w: %s is declared with kind %q", ErrSchema, decl.Name, decl.Kind)
	case !validWireName(decl.Name):
		return fmt.Errorf("%w: wire name %q must be identifiers joined by dots, such as combat.Health",
			ErrSchema, decl.Name)
	case decl.Kind == KindSnapshotter && decl.Type != nil:
		return fmt.Errorf("%w: snapshotter %s has a Go type", ErrSchema, decl.Name)
	case decl.Kind != KindSnapshotter && decl.Type == nil:
		return fmt.Errorf("%w: %s has no type", ErrSchema, decl.Name)
	case decl.Visibility > VisibilityOwner,
		decl.Visibility != VisibilityPrivate && !decl.Kind.HasVisibility(),
		decl.Visibility == VisibilityOwner && decl.Kind == KindVar:
		return fmt.Errorf("%w: %s is a %s with visibility %s", ErrSchema, decl.Name, decl.Kind, decl.Visibility)
	}

	if _, dup := b.owners[decl.Name]; dup {
		return fmt.Errorf("%w: wire name %s is declared twice", ErrSchema, decl.Name)
	}

	b.owners[decl.Name] = decl.Type

	if decl.Type == nil || (decl.Type.Name == "" && !isStruct(decl.Type)) {
		return nil
	}

	key := descKey(decl.Type)
	if other, dup := b.registered[key]; dup {
		return fmt.Errorf("%w: one Go type is declared as both %s and %s", ErrSchema, other, decl.Name)
	}

	b.registered[key] = decl.Name

	return nil
}

func (b *schemaBuilder) declare(decl Decl) error {
	switch {
	case decl.Type == nil:
		b.types[decl.Name] = &Type{Name: decl.Name, Kind: decl.Kind}
		return nil
	case isStruct(decl.Type):
		if err := b.structType(decl.Type, decl.Name, nil); err != nil {
			return err
		}

		b.types[decl.Name].Kind = decl.Kind
		b.types[decl.Name].Visibility = decl.Visibility

		return nil
	}

	// A registered scalar, array, slice or map: a message holding the value in one field.
	path := decl.Name + "." + valueField

	ref, err := b.ref(decl.Type, path, nil)
	if err != nil {
		return err
	}

	b.types[decl.Name] = &Type{
		Name:       decl.Name,
		Kind:       decl.Kind,
		Visibility: decl.Visibility,
		Fields:     []Field{{Name: valueField, Type: ref}},
	}

	return nil
}

func isStruct(d *TypeDesc) bool {
	return d.Kind == reflect.Struct && d.Special == NotSpecial
}

// structType adds the struct d to the schema under name, unless it is already there. stack is
// the path of structs that led to it.
func (b *schemaBuilder) structType(d *TypeDesc, name string, stack []ancestor) error {
	if _, done := b.types[name]; done {
		return nil
	}

	// Entered before its fields are walked: a struct may hold itself through a slice or a map.
	t := &Type{Name: name, Kind: KindStruct}
	b.types[name] = t
	b.descs[name] = d

	stack = append(slices.Clip(stack), ancestor{key: descKey(d), name: name})

	for i := range d.Fields {
		f := &d.Fields[i]
		path := name + "." + f.Name

		switch {
		case f.Name == "_":
			continue
		case f.Type.Kind == reflect.Array && f.Type.Len == 0:
			// A zero-length array holds nothing.
			continue
		case !f.Exported:
			return fmt.Errorf("%w: %s is unexported; state and message types hold exported fields only",
				ErrSchema, path)
		case !validIdent(f.Name):
			return fmt.Errorf("%w: %s: a field name must be ASCII", ErrSchema, path)
		}

		ref, err := b.ref(f.Type, path, stack)
		if err != nil {
			return err
		}

		t.Fields = append(t.Fields, Field{Name: f.Name, Type: ref})
	}

	return nil
}

// ref returns the wire type of d, found at path, adding any struct it reaches to the schema. A
// struct d holds is named path, and so is one that a slice, array or map d is holds.
func (b *schemaBuilder) ref(d *TypeDesc, path string, stack []ancestor) (TypeRef, error) {
	switch d.Special {
	case SpecialEntity:
		return TypeRef{Kind: RefEntity}, nil
	case SpecialFixed:
		return TypeRef{Kind: RefFixed}, nil
	case NotSpecial:
	}

	switch d.Kind { //nolint:exhaustive // every kind not listed is unsupported
	case reflect.Bool:
		return TypeRef{Kind: RefBool}, nil
	// An integer of 32 bits or fewer travels as a sint32 or uint32, with its width in the schema.
	// int and uint are 64 bits on every platform the engine runs on.
	case reflect.Int8:
		return TypeRef{Kind: RefSint32, Bits: 8}, nil
	case reflect.Int16:
		return TypeRef{Kind: RefSint32, Bits: 16}, nil
	case reflect.Int32:
		return TypeRef{Kind: RefSint32}, nil
	case reflect.Int, reflect.Int64:
		return TypeRef{Kind: RefSint64}, nil
	case reflect.Uint8:
		return TypeRef{Kind: RefUint32, Bits: 8}, nil
	case reflect.Uint16:
		return TypeRef{Kind: RefUint32, Bits: 16}, nil
	case reflect.Uint32:
		return TypeRef{Kind: RefUint32}, nil
	case reflect.Uint, reflect.Uint64:
		return TypeRef{Kind: RefUint64}, nil
	case reflect.Float32:
		return TypeRef{Kind: RefFloat}, nil
	case reflect.Float64:
		return TypeRef{Kind: RefDouble}, nil
	case reflect.String:
		return TypeRef{Kind: RefString}, nil
	case reflect.Array:
		return b.arrayRef(d, path, stack)
	case reflect.Slice:
		return b.sliceRef(d, path, stack)
	case reflect.Map:
		return b.mapRef(d, path, stack)
	case reflect.Struct:
		return b.structRef(d, path, stack)
	default:
		return TypeRef{}, fmt.Errorf("%w: %s is a %s, which the wire cannot carry", ErrSchema, path, d.Kind)
	}
}

// IsPlainByte reports whether d is the unnamed uint8 type, whose slices and arrays travel as bytes.
func (d *TypeDesc) IsPlainByte() bool {
	return d.Kind == reflect.Uint8 && d.Name == "" && d.Special == NotSpecial
}

func (b *schemaBuilder) sliceRef(d *TypeDesc, path string, stack []ancestor) (TypeRef, error) {
	if d.Elem.IsPlainByte() {
		return TypeRef{Kind: RefBytes}, nil
	}

	elem, err := b.ref(d.Elem, path, stack)
	if err != nil {
		return TypeRef{}, err
	}

	return TypeRef{Kind: RefList, Elem: &elem}, nil
}

func (b *schemaBuilder) arrayRef(d *TypeDesc, path string, stack []ancestor) (TypeRef, error) {
	if d.Len == 0 {
		return TypeRef{}, fmt.Errorf("%w: %s is a zero-length array", ErrSchema, path)
	}

	if d.Elem.IsPlainByte() {
		return TypeRef{Kind: RefBytes, Len: d.Len}, nil
	}

	elem, err := b.ref(d.Elem, path, stack)
	if err != nil {
		return TypeRef{}, err
	}

	return TypeRef{Kind: RefArray, Len: d.Len, Elem: &elem}, nil
}

func (b *schemaBuilder) mapRef(d *TypeDesc, path string, stack []ancestor) (TypeRef, error) {
	key, err := b.ref(d.Key, path, stack)
	if err != nil {
		return TypeRef{}, err
	}

	if !validMapKey(key) {
		return TypeRef{}, fmt.Errorf(
			"%w: %s is keyed by %s; a map key is an integer, a string, a world.Entity or a fixed.Fixed",
			ErrSchema, path, key)
	}

	elem, err := b.ref(d.Elem, path, stack)
	if err != nil {
		return TypeRef{}, err
	}

	return TypeRef{Kind: RefMap, Key: &key, Elem: &elem}, nil
}

func (b *schemaBuilder) structRef(d *TypeDesc, path string, stack []ancestor) (TypeRef, error) {
	key := descKey(d)

	// A registered struct keeps its name, and its nested structs are named from it.
	if name, ok := b.registered[key]; ok {
		if err := b.structType(d, name, nil); err != nil {
			return TypeRef{}, err
		}

		return TypeRef{Kind: RefStruct, Name: name}, nil
	}

	// A struct that holds itself names the place it was first reached.
	for _, a := range slices.Backward(stack) {
		if a.key == key {
			return TypeRef{Kind: RefStruct, Name: a.name}, nil
		}
	}

	if owner, taken := b.owners[path]; taken && owner != d {
		return TypeRef{}, fmt.Errorf("%w: %s names both a registered type and the struct held there; "+
			"register one of them under another name", ErrSchema, path)
	}

	b.owners[path] = d

	if err := b.structType(d, path, stack); err != nil {
		return TypeRef{}, err
	}

	return TypeRef{Kind: RefStruct, Name: path}, nil
}
