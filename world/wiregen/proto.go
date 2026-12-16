package wiregen

import (
	"errors"
	"fmt"
	"maps"
	"strconv"
	"strings"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/descriptorpb"

	"github.com/argus-labs/world-engine/world/wire"
)

// ErrProto reports a schema that cannot be written as a .proto file.
var ErrProto = errors.New("wiregen: cannot describe the schema in protobuf")

const (
	// A collection nested in the collection field F is carried by a message named F plus this
	// suffix, whose one field has the name below.
	wrapperSuffix = "Item"
	wrapperItems  = "Items"

	mapEntryKey   = "key"
	mapEntryValue = "value"
	protoSuffix   = ".proto"

	// leftOutNote says, in a file written for clients, that private types are not in it.
	leftOutNote = "// Private components and singletons, and the structs only they hold, are left out: no client\n" +
		"// receives them."
)

// ProtoFile is the .proto file describing a game's schema: one message per type the lock pins.
type ProtoFile struct {
	// Name is the file's name, "<package>.proto".
	Name string
	// Package is the protobuf package.
	Package  string
	Messages []*ProtoMessage
	// LeftOut is the number of private types the file leaves out, in a file written for clients.
	LeftOut int
}

// ProtoMessage is one message.
type ProtoMessage struct {
	Name string
	// WireName is the wire name of the type the message carries. It is empty for a wrapper.
	WireName string
	// Comment says what the message is, for the reader of the file.
	Comment string
	Fields  []*ProtoField
	// Nested are the wrapper messages of the fields that hold a collection inside a collection.
	Nested []*ProtoMessage
	// Reserved are the field numbers the lock has retired.
	Reserved []wire.Reserved
}

// ProtoField is one field.
type ProtoField struct {
	Name     string
	Number   uint32
	Repeated bool
	// Key is set for a map field: the key's scalar type.
	Key *ProtoType
	// Type is the field's type, or a map field's value type.
	Type ProtoType
	// Comment is detail the protobuf type does not carry, such as an array's length.
	Comment string
}

// ProtoType is a scalar or a message type.
type ProtoType struct {
	// Scalar is the protobuf scalar type. It is unset for a message.
	Scalar descriptorpb.FieldDescriptorProto_Type
	// Message is the fully qualified name of a message type, with no leading dot.
	Message string
	// local is how the file's source names the message.
	local string
	// wrapper is set for a wrapper message, which is nested in the message that uses it.
	wrapper bool
}

// MessageName returns the name of the message that carries the type with the given wire name in
// a .proto file whose package is pkg: the type's own name when its wire name starts with the
// package, as "combat.Health" does in package combat, and otherwise the whole wire name with its
// dots turned into underscores.
func MessageName(wireName, pkg string) string {
	prefix, name := wire.SplitName(wireName)
	if prefix == pkg {
		return name
	}

	return strings.ReplaceAll(prefix, ".", "_") + "_" + name
}

// Proto describes every type the lock pins as one .proto file in the protobuf package pkg. Code
// generated from it by stock protoc reads and writes the game's payloads.
//
// It is one file because protobuf files may not import each other in a circle, and types under
// two wire-name prefixes may well hold each other. Fields keep their Go names. A collection
// nested directly in another collection is carried by a wrapper message nested in the message
// that holds the field.
func Proto(lock *wire.Lock, pkg string) (*ProtoFile, error) {
	if !validPackage(pkg) {
		return nil, fmt.Errorf("%w: %q is not a protobuf package name", ErrProto, pkg)
	}

	file := &ProtoFile{Name: pkg + protoSuffix, Package: pkg}
	names := make(map[string]string, len(lock.Types))

	for i := range lock.Types {
		t := &lock.Types[i]
		name := MessageName(t.Name, pkg)

		if other, taken := names[name]; taken {
			return nil, fmt.Errorf("%w: %s and %s would both be message %s", ErrProto, other, t.Name, name)
		}

		names[name] = t.Name

		msg, err := protoMessage(t, name, pkg)
		if err != nil {
			return nil, err
		}

		file.Messages = append(file.Messages, msg)
	}

	return file, nil
}

// ClientProto is Proto for the part of the lock that clients receive: it leaves out the private
// components and singletons, and the structs only they hold. It is the .proto file `world gen`
// writes.
func ClientProto(lock *wire.Lock, pkg string) (*ProtoFile, error) {
	client := lock.WithoutPrivate()

	file, err := Proto(client, pkg)
	if err != nil {
		return nil, err
	}

	file.LeftOut = len(lock.Types) - len(client.Types)

	return file, nil
}

func validPackage(pkg string) bool {
	if pkg == "" {
		return false
	}

	for part := range strings.SplitSeq(pkg, ".") {
		if part == "" || strings.Trim(part, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789_") != "" ||
			(part[0] >= '0' && part[0] <= '9') {
			return false
		}
	}

	return true
}

func protoMessage(t *wire.Type, name, pkg string) (*ProtoMessage, error) {
	msg := &ProtoMessage{Name: name, WireName: t.Name, Reserved: t.Reserved}

	msg.Comment = fmt.Sprintf("The %s %s.", t.Kind, t.Name)
	if t.Kind.Registered() {
		msg.Comment = fmt.Sprintf("The %s %s, type ID %d.", t.Kind, t.Name, t.ID)
	}

	b := &protoBuilder{pkg: pkg, full: pkg + "." + name, wrappers: map[string]struct{}{}}

	for _, f := range t.Fields {
		field, err := b.field(msg, f.Name, f.Number, f.Type)
		if err != nil {
			return nil, err
		}

		msg.Fields = append(msg.Fields, field)
	}

	mapEntries := make(map[string]string)

	for _, f := range msg.Fields {
		if f.Key == nil {
			continue
		}

		entryName := camelCase(f.Name, true) + "Entry"
		if _, clash := b.wrappers[entryName]; clash {
			return nil, fmt.Errorf("%w: %s has a map field %s whose entry message %s clashes with a wrapper message",
				ErrProto, t.Name, f.Name, entryName)
		}

		mapEntries[entryName] = f.Name
	}

	jsonNames := make(map[string]string, len(t.Fields))

	for _, f := range t.Fields {
		if _, clash := b.wrappers[f.Name]; clash {
			return nil, fmt.Errorf("%w: %s has a field named %s, which is also the name of a wrapper message",
				ErrProto, t.Name, f.Name)
		}

		if owner, clash := mapEntries[f.Name]; clash {
			return nil, fmt.Errorf("%w: %s has a field named %s, which clashes with the map entry message of %s",
				ErrProto, t.Name, f.Name, owner)
		}

		// A protobuf compiler refuses two fields of a message that share a JSON name, which is
		// the field's name without its underscores.
		key := strings.ToLower(strings.ReplaceAll(f.Name, "_", ""))
		if other, clash := jsonNames[key]; clash {
			return nil, fmt.Errorf("%w: fields %s and %s of %s would share a JSON name; rename one",
				ErrProto, other, f.Name, t.Name)
		}

		jsonNames[key] = f.Name
	}

	msg.qualifyShadowed(nil)

	return msg, nil
}

// qualifyShadowed spells a reference to a top-level message in full when a nested wrapper or
// synthesized map-entry message in the current or an enclosing message has its name, because the
// bare name would then resolve to that nested type instead of the top-level message.
func (m *ProtoMessage) qualifyShadowed(outer map[string]struct{}) {
	scope := m.extendedShadowScope(outer)

	for _, f := range m.Fields {
		if _, shadowed := scope[f.Type.local]; shadowed && f.Type.Message != "" && !f.Type.wrapper {
			f.Type.local = "." + f.Type.Message
		}
	}

	for _, nested := range m.Nested {
		nested.qualifyShadowed(scope)
	}
}

func (m *ProtoMessage) extendedShadowScope(outer map[string]struct{}) map[string]struct{} {
	scope := outer
	copied := false
	ensureOwned := func() {
		if copied {
			return
		}

		scope = maps.Clone(outer)
		if scope == nil {
			scope = make(map[string]struct{})
		}

		copied = true
	}

	for _, nested := range m.Nested {
		ensureOwned()

		scope[nested.Name] = struct{}{}
	}

	for _, f := range m.Fields {
		if f.Key != nil {
			ensureOwned()

			scope[camelCase(f.Name, true)+"Entry"] = struct{}{}
		}
	}

	return scope
}

type protoBuilder struct {
	pkg string
	// full is the fully qualified name of the message being built.
	full string
	// wrappers collects the name of every wrapper nested in the top-level message.
	wrappers map[string]struct{}
}

// field builds the field name of type ref inside the message parent, whose full name is b.full.
func (b *protoBuilder) field(parent *ProtoMessage, name string, number uint32, ref wire.TypeRef) (*ProtoField, error) {
	field := &ProtoField{Name: name, Number: number}

	var err error

	switch ref.Kind { //nolint:exhaustive // scalars and structs share the default case
	case wire.RefList:
		field.Repeated = true
		field.Type, err = b.elem(parent, name, *ref.Elem)
	case wire.RefArray:
		field.Repeated = true
		field.Comment = fmt.Sprintf("An array: no elements, or exactly %d.", ref.Len)
		field.Type, err = b.elem(parent, name, *ref.Elem)
	case wire.RefMap:
		key, keyErr := b.scalar(*ref.Key)
		if keyErr != nil {
			return nil, keyErr
		}

		field.Key = &key
		field.Type, err = b.elem(parent, name, *ref.Elem)
	default:
		if ref.Kind == wire.RefBytes && ref.Len > 0 {
			field.Comment = fmt.Sprintf("A byte array: no bytes, or exactly %d.", ref.Len)
		}

		field.Type, err = b.scalar(ref)
	}

	return field, err
}

// elem returns the type of an element of the repeated or map field name. An element that is
// itself a collection gets a wrapper message nested in parent.
func (b *protoBuilder) elem(parent *ProtoMessage, name string, ref wire.TypeRef) (ProtoType, error) {
	if !ref.Collection() {
		return b.scalar(ref)
	}

	wrapper := &ProtoMessage{
		Name:    name + wrapperSuffix,
		Comment: fmt.Sprintf("One element of %s: protobuf cannot nest a collection in another directly.", name),
	}
	parent.Nested = append(parent.Nested, wrapper)
	b.wrappers[wrapper.Name] = struct{}{}

	inner := &protoBuilder{pkg: b.pkg, full: b.full + "." + wrapper.Name, wrappers: b.wrappers}

	items, err := inner.field(wrapper, wrapperItems, 1, ref)
	if err != nil {
		return ProtoType{}, err
	}

	wrapper.Fields = []*ProtoField{items}

	return ProtoType{Message: inner.full, local: wrapper.Name, wrapper: true}, nil
}

// scalar returns the protobuf type of a scalar or struct.
func (b *protoBuilder) scalar(ref wire.TypeRef) (ProtoType, error) {
	switch ref.Kind {
	case wire.RefBool:
		return ProtoType{Scalar: descriptorpb.FieldDescriptorProto_TYPE_BOOL}, nil
	case wire.RefSint32:
		return ProtoType{Scalar: descriptorpb.FieldDescriptorProto_TYPE_SINT32}, nil
	case wire.RefSint64:
		return ProtoType{Scalar: descriptorpb.FieldDescriptorProto_TYPE_SINT64}, nil
	case wire.RefUint32:
		return ProtoType{Scalar: descriptorpb.FieldDescriptorProto_TYPE_UINT32}, nil
	case wire.RefUint64:
		return ProtoType{Scalar: descriptorpb.FieldDescriptorProto_TYPE_UINT64}, nil
	case wire.RefFloat:
		return ProtoType{Scalar: descriptorpb.FieldDescriptorProto_TYPE_FLOAT}, nil
	case wire.RefDouble:
		return ProtoType{Scalar: descriptorpb.FieldDescriptorProto_TYPE_DOUBLE}, nil
	case wire.RefString:
		return ProtoType{Scalar: descriptorpb.FieldDescriptorProto_TYPE_STRING}, nil
	case wire.RefBytes:
		return ProtoType{Scalar: descriptorpb.FieldDescriptorProto_TYPE_BYTES}, nil
	case wire.RefEntity:
		return ProtoType{Scalar: descriptorpb.FieldDescriptorProto_TYPE_FIXED64}, nil
	case wire.RefFixed:
		return ProtoType{Scalar: descriptorpb.FieldDescriptorProto_TYPE_SFIXED64}, nil
	case wire.RefStruct:
		name := MessageName(ref.Name, b.pkg)
		return ProtoType{Message: b.pkg + "." + name, local: name}, nil
	case wire.RefList, wire.RefArray, wire.RefMap:
	}

	return ProtoType{}, fmt.Errorf("%w: %s is not a scalar", ErrProto, ref)
}

// source returns the type as .proto source.
func (t ProtoType) source() string {
	if t.Message == "" {
		return strings.ToLower(strings.TrimPrefix(t.Scalar.String(), "TYPE_"))
	}

	return t.local
}

// Format returns the file as .proto source.
func (f *ProtoFile) Format() []byte {
	var b strings.Builder

	b.WriteString("// Code generated by world gen. DO NOT EDIT.\n")
	b.WriteString("//\n")
	b.WriteString("// The wire schema that world.lock pins, as protobuf. Fields keep their Go names. FRAME.md\n")
	b.WriteString("// in world/wire says how the shard encodes a value of each type.\n\n")
	b.WriteString("syntax = \"proto3\";\n\n")
	b.WriteString("package " + f.Package + ";\n")

	// Said without a count, so that a change to the private types alone leaves the file as it is.
	if f.LeftOut > 0 {
		b.WriteString("\n" + leftOutNote + "\n")
	}

	for _, msg := range f.Messages {
		b.WriteByte('\n')
		msg.format(&b, "")
	}

	return []byte(b.String())
}

func (m *ProtoMessage) format(b *strings.Builder, indent string) {
	fmt.Fprintf(b, "%s// %s\n%smessage %s {\n", indent, m.Comment, indent, m.Name)

	inner := indent + "  "

	if len(m.Reserved) > 0 {
		numbers := make([]string, 0, len(m.Reserved))
		for _, r := range m.Reserved {
			numbers = append(numbers, strconv.FormatUint(uint64(r.Number), 10))
		}

		fmt.Fprintf(b, "%sreserved %s;\n\n", inner, strings.Join(numbers, ", "))
	}

	for _, nested := range m.Nested {
		nested.format(b, inner)
		b.WriteByte('\n')
	}

	for _, f := range m.Fields {
		if f.Comment != "" {
			fmt.Fprintf(b, "%s// %s\n", inner, f.Comment)
		}

		typ := f.Type.source()

		switch {
		case f.Key != nil:
			typ = fmt.Sprintf("map<%s, %s>", f.Key.source(), typ)
		case f.Repeated:
			typ = "repeated " + typ
		}

		fmt.Fprintf(b, "%s%s %s = %d;\n", inner, typ, f.Name, f.Number)
	}

	b.WriteString(indent + "}\n")
}

// Descriptor returns the file as a FileDescriptorProto, the form protobuf libraries load. It
// describes exactly what Format writes.
func (f *ProtoFile) Descriptor() *descriptorpb.FileDescriptorProto {
	fd := &descriptorpb.FileDescriptorProto{
		Name:    new(f.Name),
		Package: new(f.Package),
		Syntax:  new("proto3"),
	}

	for _, msg := range f.Messages {
		fd.MessageType = append(fd.MessageType, msg.descriptor(f.Package+"."+msg.Name))
	}

	return fd
}

func (m *ProtoMessage) descriptor(full string) *descriptorpb.DescriptorProto {
	d := &descriptorpb.DescriptorProto{Name: new(m.Name)}

	for _, r := range m.Reserved {
		d.ReservedRange = append(d.ReservedRange, &descriptorpb.DescriptorProto_ReservedRange{
			Start: new(int32(r.Number)),     //nolint:gosec // G115: a field number is under 2^29
			End:   new(int32(r.Number) + 1), //nolint:gosec // G115: a field number is under 2^29
		})
	}

	// protoc lists a message's nested types in source order, with the entry message of each map
	// field at the point the field is declared. Nested wrappers are declared before the fields.
	for _, nested := range m.Nested {
		d.NestedType = append(d.NestedType, nested.descriptor(full+"."+nested.Name))
	}

	for _, f := range m.Fields {
		fd := &descriptorpb.FieldDescriptorProto{
			Name:     new(f.Name),
			JsonName: new(camelCase(f.Name, false)),
			Number:   new(int32(f.Number)), //nolint:gosec // G115: a field number is under 2^29
			Label:    descriptorpb.FieldDescriptorProto_LABEL_OPTIONAL.Enum(),
		}

		if f.Repeated || f.Key != nil {
			fd.Label = descriptorpb.FieldDescriptorProto_LABEL_REPEATED.Enum()
		}

		if f.Key != nil {
			entry := mapEntry(f)
			d.NestedType = append(d.NestedType, entry)
			fd.Type = descriptorpb.FieldDescriptorProto_TYPE_MESSAGE.Enum()
			fd.TypeName = new("." + full + "." + entry.GetName())
		} else {
			f.Type.set(fd)
		}

		d.Field = append(d.Field, fd)
	}

	return d
}

// set fills in the type of a field descriptor.
func (t ProtoType) set(fd *descriptorpb.FieldDescriptorProto) {
	if t.Message == "" {
		fd.Type = t.Scalar.Enum()
		return
	}

	fd.Type = descriptorpb.FieldDescriptorProto_TYPE_MESSAGE.Enum()
	fd.TypeName = new("." + t.Message)
}

// mapEntry returns the entry message protoc synthesises for a map field.
func mapEntry(f *ProtoField) *descriptorpb.DescriptorProto {
	key := &descriptorpb.FieldDescriptorProto{
		Name: new(mapEntryKey), JsonName: new(mapEntryKey), Number: proto.Int32(1),
		Label: descriptorpb.FieldDescriptorProto_LABEL_OPTIONAL.Enum(),
	}
	f.Key.set(key)

	value := &descriptorpb.FieldDescriptorProto{
		Name: new(mapEntryValue), JsonName: new(mapEntryValue), Number: proto.Int32(2),
		Label: descriptorpb.FieldDescriptorProto_LABEL_OPTIONAL.Enum(),
	}
	f.Type.set(value)

	return &descriptorpb.DescriptorProto{
		Name:    new(camelCase(f.Name, true) + "Entry"),
		Field:   []*descriptorpb.FieldDescriptorProto{key, value},
		Options: &descriptorpb.MessageOptions{MapEntry: new(true)},
	}
}

// camelCase is protoc's rule for deriving a name from a field name: underscores are dropped and
// the letter after each is capitalised, and so is the first letter when upperFirst is set.
func camelCase(name string, upperFirst bool) string {
	out := make([]byte, 0, len(name))
	upper := upperFirst

	for i := range len(name) {
		c := name[i]

		switch {
		case c == '_':
			upper = true
		case upper && c >= 'a' && c <= 'z':
			out = append(out, c-'a'+'A')
			upper = false
		default:
			out = append(out, c)
			upper = false
		}
	}

	return string(out)
}
