package wire

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
)

// ErrSchema reports a Go type the wire layer cannot describe.
var ErrSchema = errors.New("wire: invalid schema")

// Kind is the kind of a schema type. The kinds a world registers are spelled as [world.Kind]
// spells them, so world.Kind(k) converts one.
type Kind string

// Kinds of schema type. All but KindStruct are registered with the shard and have a type ID.
const (
	// KindTable is the row type of a [world.Table]. Public and owner tables replicate.
	KindTable Kind = "table"
	// KindVar is the value type of a [world.Var]. Public vars replicate.
	KindVar Kind = "var"
	// KindTimers is the message type of a [world.Timers] store: server state, held in snapshots.
	KindTimers Kind = "timers"
	// KindOutbox is the message type of a [world.Outbox]. A host encodes what a tick sent with
	// the type's codec to hand it to another shard, and durable posts are held in snapshots.
	KindOutbox Kind = "outbox"
	// KindCommand is a command players send.
	KindCommand Kind = "command"
	// KindInput is an input that hosts, platform links and other shards send.
	KindInput Kind = "input"
	// KindEvent is an event a tick emits to clients.
	KindEvent Kind = "event"
	// KindSnapshotter is a custom snapshot section, registered with [world.RegisterSnapshotter].
	// It has a type ID but no Go type and no fields: the section's format is its own, versioned.
	KindSnapshotter Kind = "snapshotter"
	// KindStruct is a struct type that registered types hold. It has no type ID.
	KindStruct Kind = "struct"
)

// Registered reports whether types of this kind are registered with the shard and so have a
// type ID.
func (k Kind) Registered() bool {
	switch k {
	case KindTable, KindVar, KindTimers, KindOutbox, KindCommand, KindInput, KindEvent, KindSnapshotter:
		return true
	case KindStruct:
		return false
	}

	return false
}

func parseKind(s string) (Kind, bool) {
	if k := Kind(s); k.Registered() || k == KindStruct {
		return k, true
	}

	return "", false
}

// RefKind is the wire-level kind of a field type.
type RefKind uint8

// Field type kinds. The scalar kinds are named after the protobuf type that carries them, except
// RefEntity (fixed64) and RefFixed (sfixed64), which keep their meaning for SDK generators.
const (
	RefBool RefKind = iota + 1
	RefSint32
	RefSint64
	RefUint32
	RefUint64
	RefFloat
	RefDouble
	RefString
	// RefBytes is a []byte, or a [Len]byte when Len is not zero.
	RefBytes
	RefEntity
	RefFixed
	RefStruct
	RefList
	RefArray
	RefMap
)

const (
	refListPrefix  = "list<"
	refArrayPrefix = "array<"
	refMapPrefix   = "map<"
	refBytesPrefix = "bytes<"
	refBytes       = "bytes"
)

// TypeRef is the type of a field as the wire sees it.
type TypeRef struct {
	Kind RefKind
	// Bits is the width of the Go integer behind a RefSint32 or RefUint32 when it is narrower than
	// 32 bits: 8 or 16. It is zero for a 32-bit integer and for every other kind. The wire carries
	// a narrow integer as a sint32 or uint32 all the same, but a decoder refuses a value the Go
	// type cannot hold, so the lock records the width: a narrower one is a retype.
	Bits int
	// Name is the wire name of the struct type, for RefStruct.
	Name string
	// Len is the length of a RefArray, or of a fixed-length RefBytes.
	Len int
	// Key is the key type of a RefMap.
	Key *TypeRef
	// Elem is the element type of a RefList or RefArray, or the value type of a RefMap.
	Elem *TypeRef
}

// scalarNames maps the scalar kinds to their spelling in a lock.
func scalarName(k RefKind) string {
	switch k {
	case RefBool:
		return "bool"
	case RefSint32:
		return "sint32"
	case RefSint64:
		return "sint64"
	case RefUint32:
		return "uint32"
	case RefUint64:
		return "uint64"
	case RefFloat:
		return "float"
	case RefDouble:
		return "double"
	case RefString:
		return "string"
	case RefEntity:
		return "entity"
	case RefFixed:
		return "fixed"
	case RefBytes, RefStruct, RefList, RefArray, RefMap:
		return ""
	}

	return ""
}

func scalarKind(name string) (RefKind, bool) {
	for k := RefBool; k <= RefFixed; k++ {
		if k != RefBytes && scalarName(k) == name {
			return k, true
		}
	}

	return 0, false
}

// narrowRef returns the integer narrower than 32 bits that a lock spells name: sint8, sint16,
// uint8 or uint16.
func narrowRef(name string) (TypeRef, bool) {
	for _, k := range [...]RefKind{RefSint32, RefUint32} {
		for _, bits := range [...]int{8, 16} {
			if r := (TypeRef{Kind: k, Bits: bits}); r.String() == name {
				return r, true
			}
		}
	}

	return TypeRef{}, false
}

// String returns the canonical spelling of the type, as a lock writes it: a scalar name, a struct's
// wire name, "bytes", "bytes<16>", "list<T>", "array<3,T>" or "map<K,V>". An integer narrower than
// 32 bits is spelled by its width, "sint8" or "uint16", though it travels as a sint32 or uint32.
func (r TypeRef) String() string {
	switch r.Kind {
	case RefBytes:
		if r.Len > 0 {
			return refBytesPrefix + strconv.Itoa(r.Len) + ">"
		}

		return refBytes
	case RefStruct:
		return r.Name
	case RefList:
		return refListPrefix + r.Elem.String() + ">"
	case RefArray:
		return refArrayPrefix + strconv.Itoa(r.Len) + "," + r.Elem.String() + ">"
	case RefMap:
		return refMapPrefix + r.Key.String() + "," + r.Elem.String() + ">"
	case RefSint32, RefUint32:
		if r.Bits != 0 {
			return strings.TrimSuffix(scalarName(r.Kind), "32") + strconv.Itoa(r.Bits)
		}

		return scalarName(r.Kind)
	case RefBool, RefSint64, RefUint64, RefFloat, RefDouble, RefString, RefEntity, RefFixed:
		return scalarName(r.Kind)
	}

	return "invalid"
}

// Equal reports whether r and o are the same type.
func (r TypeRef) Equal(o TypeRef) bool {
	return r.String() == o.String()
}

// intWidth returns the width in bits of the Go integer behind a RefSint32 or RefUint32, and zero
// for every other kind.
func (r TypeRef) intWidth() int {
	switch {
	case r.Kind != RefSint32 && r.Kind != RefUint32:
		return 0
	case r.Bits == 0:
		return 32
	}

	return r.Bits
}

// widened reports whether now is was with one or more integers made wider within their kind,
// int8 to int16 or int32 or uint8 to uint16 or uint32, and nothing else changed. Every value of
// was fits now and travels the same way, so what was written as was reads as now.
func widened(was, now TypeRef) bool {
	return !was.Equal(now) && fitsIn(was, now)
}

// fitsIn reports whether now is was, or was with integers made wider within their kind.
func fitsIn(was, now TypeRef) bool {
	switch {
	case was.Kind != now.Kind, was.Len != now.Len, was.Name != now.Name, was.intWidth() > now.intWidth(),
		(was.Key == nil) != (now.Key == nil), (was.Elem == nil) != (now.Elem == nil):
		return false
	case was.Key != nil && !fitsIn(*was.Key, *now.Key):
		return false
	}

	return was.Elem == nil || fitsIn(*was.Elem, *now.Elem)
}

// Collection reports whether the type is a list, array or map: something protobuf cannot nest
// directly inside another collection.
func (r TypeRef) Collection() bool {
	return r.Kind == RefList || r.Kind == RefArray || r.Kind == RefMap
}

// Packed reports whether a list or array of this type is written as one packed field.
func (r TypeRef) Packed() bool {
	switch r.Kind {
	case RefBool, RefSint32, RefSint64, RefUint32, RefUint64, RefFloat, RefDouble, RefEntity, RefFixed:
		return true
	case RefString, RefBytes, RefStruct, RefList, RefArray, RefMap:
		return false
	}

	return false
}

// ParseTypeRef parses the spelling String produces.
func ParseTypeRef(s string) (TypeRef, error) {
	ref, rest, err := parseRef(s)
	if err != nil {
		return TypeRef{}, err
	}

	if rest != "" {
		return TypeRef{}, fmt.Errorf("%w: unexpected %q after type %q", ErrLockSyntax, rest, s[:len(s)-len(rest)])
	}

	return ref, nil
}

// parseRef parses one type at the start of s and returns what follows it.
func parseRef(s string) (TypeRef, string, error) {
	switch {
	case strings.HasPrefix(s, refListPrefix):
		elem, rest, err := parseRef(s[len(refListPrefix):])
		if err != nil {
			return TypeRef{}, "", err
		}

		rest, err = expect(rest, ">")

		return TypeRef{Kind: RefList, Elem: &elem}, rest, err
	case strings.HasPrefix(s, refArrayPrefix):
		return parseArrayRef(s[len(refArrayPrefix):])
	case strings.HasPrefix(s, refMapPrefix):
		return parseMapRef(s[len(refMapPrefix):])
	case strings.HasPrefix(s, refBytesPrefix):
		n, rest, err := parseLen(s[len(refBytesPrefix):])
		if err != nil {
			return TypeRef{}, "", err
		}

		rest, err = expect(rest, ">")

		return TypeRef{Kind: RefBytes, Len: n}, rest, err
	}

	end := strings.IndexAny(s, ",<>")
	if end < 0 {
		end = len(s)
	}

	name, rest := s[:end], s[end:]

	switch {
	case name == refBytes:
		return TypeRef{Kind: RefBytes}, rest, nil
	case !validWireName(name) && !validIdent(name):
		return TypeRef{}, "", fmt.Errorf("%w: %q is not a type", ErrLockSyntax, name)
	}

	if k, ok := scalarKind(name); ok {
		return TypeRef{Kind: k}, rest, nil
	}

	if ref, ok := narrowRef(name); ok {
		return ref, rest, nil
	}

	if !validWireName(name) {
		return TypeRef{}, "", fmt.Errorf("%w: %q is not a type", ErrLockSyntax, name)
	}

	return TypeRef{Kind: RefStruct, Name: name}, rest, nil
}

func parseArrayRef(s string) (TypeRef, string, error) {
	n, rest, err := parseLen(s)
	if err != nil {
		return TypeRef{}, "", err
	}

	if rest, err = expect(rest, ","); err != nil {
		return TypeRef{}, "", err
	}

	elem, rest, err := parseRef(rest)
	if err != nil {
		return TypeRef{}, "", err
	}

	rest, err = expect(rest, ">")

	return TypeRef{Kind: RefArray, Len: n, Elem: &elem}, rest, err
}

func parseMapRef(s string) (TypeRef, string, error) {
	key, rest, err := parseRef(s)
	if err != nil {
		return TypeRef{}, "", err
	}

	if !validMapKey(key) {
		return TypeRef{}, "", fmt.Errorf("%w: %s cannot be a map key", ErrLockSyntax, key)
	}

	if rest, err = expect(rest, ","); err != nil {
		return TypeRef{}, "", err
	}

	elem, rest, err := parseRef(rest)
	if err != nil {
		return TypeRef{}, "", err
	}

	rest, err = expect(rest, ">")

	return TypeRef{Kind: RefMap, Key: &key, Elem: &elem}, rest, err
}

// parseLen parses the positive decimal length at the start of s.
func parseLen(s string) (int, string, error) {
	end := 0
	for end < len(s) && s[end] >= '0' && s[end] <= '9' {
		end++
	}

	n, err := strconv.Atoi(s[:end])
	if err != nil || n <= 0 || s[0] == '0' {
		return 0, "", fmt.Errorf("%w: %q does not start with a length", ErrLockSyntax, s)
	}

	return n, s[end:], nil
}

func expect(s, token string) (string, error) {
	if !strings.HasPrefix(s, token) {
		return "", fmt.Errorf("%w: expected %q before %q", ErrLockSyntax, token, s)
	}

	return s[len(token):], nil
}

func validMapKey(key TypeRef) bool {
	switch key.Kind {
	case RefSint32, RefSint64, RefUint32, RefUint64, RefString, RefEntity, RefFixed:
		return true
	case RefBool, RefFloat, RefDouble, RefBytes, RefStruct, RefList, RefArray, RefMap:
		return false
	}

	return false
}

// validIdent reports whether s is an ASCII identifier: what protobuf accepts as a name.
func validIdent(s string) bool {
	if s == "" {
		return false
	}

	for i := range len(s) {
		c := s[i]

		switch {
		case c == '_', c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z':
		case c >= '0' && c <= '9' && i > 0:
		default:
			return false
		}
	}

	return true
}

// validWireName reports whether s is two or more identifiers joined by dots, such as
// "player.State".
func validWireName(s string) bool {
	parts := strings.Split(s, ".")
	if len(parts) < 2 {
		return false
	}

	for _, part := range parts {
		if !validIdent(part) {
			return false
		}
	}

	return true
}

// SplitName splits a wire name at its last dot: "player.State" into "player" and "State".
func SplitName(name string) (string, string) {
	before, after, ok := strings.CutLast(name, ".")
	if !ok {
		return "", name
	}

	return before, after
}

// Field is one field of a schema type.
type Field struct {
	// Name is the Go field name.
	Name string
	// Number is the protobuf field number. It is zero in a schema that no lock has numbered.
	Number uint32
	Type   TypeRef
}

// Reserved is a field number a lock has retired: the field was removed or retyped.
type Reserved struct {
	Number uint32
	// Name is the name the field had.
	Name string
}

// Type is one message of the schema: a registered type, or a struct that registered types hold.
type Type struct {
	// Name is the wire name: the name a registered type was registered under, such as
	// "player.State", and for a struct that registered types hold, the name of the type that
	// holds it and the field it is in, such as "player.State.Pos". See [Build].
	Name string
	Kind Kind
	// Visibility is that of a table or var. It is zero for every other kind.
	Visibility Visibility
	// ID is the type ID. It is zero for a struct, and in a schema that no lock has numbered.
	ID uint32
	// Fields are in Go declaration order in a schema derived from Go types, and in field-number
	// order in a lock.
	Fields []Field
	// Reserved lists the field numbers a lock has retired, in ascending order.
	Reserved []Reserved
}

// Field returns the field with the given name.
func (t *Type) Field(name string) (*Field, bool) {
	for i := range t.Fields {
		if t.Fields[i].Name == name {
			return &t.Fields[i], true
		}
	}

	return nil, false
}

// Schema describes every type a shard puts on the wire, sorted by wire name.
type Schema struct {
	Types []Type
}

// Type returns the type with the given wire name.
func (s *Schema) Type(name string) (*Type, bool) {
	return findType(s.Types, name)
}

func findType(types []Type, name string) (*Type, bool) {
	for i := range types {
		if types[i].Name == name {
			return &types[i], true
		}
	}

	return nil, false
}
