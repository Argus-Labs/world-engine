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
	// SpecialList is world.List[Elem].
	SpecialList
	// SpecialMap is world.Map[Key, Elem].
	SpecialMap
)

// TypeDesc describes a Go type in the terms the wire layer needs, whoever read the type: [Reflect]
// builds descriptions from reflection, and `world gen` builds the same ones from source. [Build]
// turns either into a [Schema], so the two always agree.
//
// One Go type has one TypeDesc: a description is shared by every place that uses the type, and a
// type that holds itself through a List or Map points back at its own description.
type TypeDesc struct {
	// Kind is the kind of the Go type's underlying type.
	Kind    reflect.Kind
	Special Special
	// PkgPath and Name identify a named type. Both are empty for an unnamed one.
	PkgPath string
	Name    string
	// PkgName is the name of the package a named type is declared in, as its package clause has
	// it. This is the default namespace for nested structs.
	PkgName string
	// Len is an array's length.
	Len int
	// Key is a Map's key type.
	Key *TypeDesc
	// Elem is the element type of a List or array, or a Map's value type.
	Elem *TypeDesc
	// Fields are a struct's fields in declaration order.
	Fields []FieldDesc
	// WireName is the struct's wire name. Build fills it in.
	WireName string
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
	// Name is the wire name, "<module>.<TypeName>".
	Name string
	Kind Kind
	// Visibility is that of a component or singleton, and zero for every other kind.
	Visibility Visibility
	Type       *TypeDesc
}

// valueField is the name of the single field of a registered type that is not a struct, such as
// `type Score int`. On the wire it is a message whose field 1 holds the value.
const valueField = "Value"

// Build derives the schema of a set of registered types. It fills in the WireName of every struct
// description it reaches. The schema carries no type IDs or field numbers: a lock assigns those.
func Build(decls []Decl) (Schema, error) {
	return build(decls, false)
}

func build(decls []Decl, nameAnonymous bool) (Schema, error) {
	b := &schemaBuilder{
		types:         make(map[string]*Type),
		owners:        make(map[string]*TypeDesc),
		nameAnonymous: nameAnonymous,
	}

	// Registered names first, so that a registered struct held by another type keeps its name.
	for _, decl := range decls {
		if err := b.claim(decl); err != nil {
			return Schema{}, err
		}
	}

	for _, decl := range decls {
		if err := b.declare(decl); err != nil {
			return Schema{}, err
		}
	}

	schema := Schema{Types: make([]Type, 0, len(b.types))}
	for _, t := range b.types { //world:allow maprange collected, then sorted by name, which is the key
		schema.Types = append(schema.Types, *t)
	}

	slices.SortFunc(schema.Types, func(x, y Type) int { return strings.Compare(x.Name, y.Name) })

	return schema, nil
}

type schemaBuilder struct {
	types map[string]*Type
	// owners records which Go type holds each wire name, to catch two types that would share one.
	owners        map[string]*TypeDesc
	nameAnonymous bool
}

func (b *schemaBuilder) claim(decl Decl) error {
	switch {
	case !decl.Kind.Registered():
		return fmt.Errorf("%w: %s is declared with kind %q", ErrSchema, decl.Name, decl.Kind)
	case !validWireName(decl.Name):
		return fmt.Errorf("%w: wire name %q must be identifiers joined by dots, such as combat.Health",
			ErrSchema, decl.Name)
	case decl.Type == nil:
		return fmt.Errorf("%w: %s has no type", ErrSchema, decl.Name)
	case decl.Visibility > VisibilityOwner,
		decl.Visibility != VisibilityPrivate && !decl.Kind.HasVisibility():
		return fmt.Errorf("%w: %s is a %s with visibility %s", ErrSchema, decl.Name, decl.Kind, decl.Visibility)
	}

	if _, dup := b.owners[decl.Name]; dup {
		return fmt.Errorf("%w: wire name %s is declared twice", ErrSchema, decl.Name)
	}

	b.owners[decl.Name] = decl.Type

	if strings.ContainsRune(decl.Type.Name, '[') {
		return fmt.Errorf(
			"%w: %s is the generic type %s; declare a concrete type",
			ErrSchema,
			decl.Name,
			decl.Type.Name,
		)
	}

	if !isStruct(decl.Type) {
		return nil
	}

	if decl.Type.WireName != "" && decl.Type.WireName != decl.Name {
		return fmt.Errorf("%w: one Go type is declared as both %s and %s", ErrSchema, decl.Type.WireName, decl.Name)
	}

	decl.Type.WireName = decl.Name

	return nil
}

func (b *schemaBuilder) declare(decl Decl) error {
	if isStruct(decl.Type) {
		if err := b.structType(decl.Type, decl.Name); err != nil {
			return err
		}

		b.types[decl.Name].Kind = decl.Kind
		b.types[decl.Name].Visibility = decl.Visibility

		return nil
	}

	// A registered scalar or array: a message holding the value in one field.
	ref, err := b.ref(decl.Type, decl.Name)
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

// structType adds the struct d to the schema under name, unless it is already there.
func (b *schemaBuilder) structType(d *TypeDesc, name string) error {
	if _, done := b.types[name]; done {
		return nil
	}

	// Entered before its fields are walked: a struct may hold itself through a List or a Map.
	t := &Type{Name: name, Kind: KindStruct}
	b.types[name] = t

	for i := range d.Fields {
		f := &d.Fields[i]
		path := name + "." + f.Name

		switch {
		case f.Name == "_":
			continue
		case f.Type.Kind == reflect.Array && f.Type.Len == 0:
			// A zero-length array holds nothing; the core does not hash it either.
			continue
		case !f.Exported:
			return fmt.Errorf("%w: %s is unexported; state and message types hold exported fields only",
				ErrSchema, path)
		case !validIdent(f.Name):
			return fmt.Errorf("%w: %s: a field name must be ASCII", ErrSchema, path)
		}

		ref, err := b.ref(f.Type, path)
		if err != nil {
			return err
		}

		t.Fields = append(t.Fields, Field{Name: f.Name, Type: ref})
	}

	return nil
}

// ref returns the wire type of d, adding any struct it reaches to the schema. path says where d
// was found, for errors.
func (b *schemaBuilder) ref(d *TypeDesc, path string) (TypeRef, error) {
	switch d.Special {
	case SpecialEntity:
		return TypeRef{Kind: RefEntity}, nil
	case SpecialFixed:
		return TypeRef{Kind: RefFixed}, nil
	case SpecialList:
		return b.listRef(d, path)
	case SpecialMap:
		return b.mapRef(d, path)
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
		return b.arrayRef(d, path)
	case reflect.Struct:
		return b.structRef(d, path)
	default:
		return TypeRef{}, fmt.Errorf("%w: %s is a %s, which the wire cannot carry", ErrSchema, path, d.Kind)
	}
}

// IsPlainByte reports whether d is the unnamed uint8 type, whose lists and arrays travel as bytes.
func (d *TypeDesc) IsPlainByte() bool {
	return d.Kind == reflect.Uint8 && d.Name == "" && d.Special == NotSpecial
}

func (b *schemaBuilder) listRef(d *TypeDesc, path string) (TypeRef, error) {
	if d.Elem.IsPlainByte() {
		return TypeRef{Kind: RefBytes}, nil
	}

	elem, err := b.ref(d.Elem, path+"[]")
	if err != nil {
		return TypeRef{}, err
	}

	return TypeRef{Kind: RefList, Elem: &elem}, nil
}

func (b *schemaBuilder) arrayRef(d *TypeDesc, path string) (TypeRef, error) {
	if d.Len == 0 {
		return TypeRef{}, fmt.Errorf("%w: %s is a zero-length array", ErrSchema, path)
	}

	if d.Elem.IsPlainByte() {
		return TypeRef{Kind: RefBytes, Len: d.Len}, nil
	}

	elem, err := b.ref(d.Elem, path+"[]")
	if err != nil {
		return TypeRef{}, err
	}

	return TypeRef{Kind: RefArray, Len: d.Len, Elem: &elem}, nil
}

func (b *schemaBuilder) mapRef(d *TypeDesc, path string) (TypeRef, error) {
	key, err := b.ref(d.Key, path+"[key]")
	if err != nil {
		return TypeRef{}, err
	}

	if !validMapKey(key) {
		return TypeRef{}, fmt.Errorf("%w: %s is keyed by %s, which cannot be a map key", ErrSchema, path, key)
	}

	elem, err := b.ref(d.Elem, path+"[]")
	if err != nil {
		return TypeRef{}, err
	}

	return TypeRef{Kind: RefMap, Key: &key, Elem: &elem}, nil
}

func (b *schemaBuilder) structRef(d *TypeDesc, path string) (TypeRef, error) {
	name, err := b.structName(d, path)
	if err != nil {
		return TypeRef{}, err
	}

	if err := b.structType(d, name); err != nil {
		return TypeRef{}, err
	}

	return TypeRef{Kind: RefStruct, Name: name}, nil
}

// structName returns the wire name of a struct that registered types hold: the name it was
// registered under if it was, and otherwise its wire namespace and Go type name.
func (b *schemaBuilder) structName(d *TypeDesc, path string) (string, error) {
	if d.WireName != "" {
		return d.WireName, nil
	}

	var name string

	switch {
	case d.Name == "" && b.nameAnonymous:
		name = anonymousName(path)
	case d.Name == "":
		return "", fmt.Errorf("%w: %s is an anonymous struct; give the type a name", ErrSchema, path)
	case strings.ContainsRune(d.Name, '['):
		return "", fmt.Errorf("%w: %s is the generic type %s; declare a concrete type", ErrSchema, path, d.Name)
	default:
		name = wireNamespace(d) + "." + d.Name
	}

	if !validWireName(name) {
		return "", fmt.Errorf("%w: %s: %q cannot be a wire name", ErrSchema, path, name)
	}

	if owner, taken := b.owners[name]; taken && owner != d {
		return "", fmt.Errorf("%w: %s: two Go types would share the wire name %s (%s.%s and %s.%s)",
			ErrSchema, path, name, owner.PkgPath, owner.Name, d.PkgPath, d.Name)
	}

	b.owners[name] = d
	d.WireName = name

	return name, nil
}

// Nested structs have no module declaration. Keep their original namespaces
// across framework package moves so existing world.lock files and snapshots
// stay readable. Match the full path to leave same-named game packages alone.
func wireNamespace(d *TypeDesc) string {
	switch d.PkgPath {
	case CorePkgPath() + "/intershard":
		return "isc"
	case CorePkgPath() + "/physics":
		return "physics2d"
	default:
		return d.PkgName
	}
}

// anonymousName names an anonymous struct after the place it was found, "combat.Health.Pos[]"
// giving "combat.Health_Pos_". Only tests name anonymous structs.
func anonymousName(path string) string {
	prefix, rest, _ := strings.Cut(path, ".")

	return prefix + "." + strings.Map(func(r rune) rune {
		if r == '.' || r == '[' || r == ']' {
			return '_'
		}

		return r
	}, rest)
}
