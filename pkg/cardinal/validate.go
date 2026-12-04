package cardinal

import (
	"errors"
	"net/netip"
	"reflect"
	"regexp"
	"strings"
	"time"

	"github.com/argus-labs/world-engine/pkg/immutable"
	"github.com/rotisserie/eris"
)

var componentNamePattern = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_]*$`)

// validateComponentName validates that a component name follows expr identifier rules.
// See: https://expr-lang.org/docs/language-definition#variables.
func validateComponentName(name string) error {
	if name == "" {
		return eris.New("component name cannot be empty")
	}

	if !componentNamePattern.MatchString(name) {
		return eris.Errorf(
			"component name '%s' is invalid: must start with a letter or underscore, "+
				"and contain only letters, digits, and underscores",
			name,
		)
	}

	return nil
}

// validateType reports every exported field of t that cannot be encoded cleanly in a snapshot or
// wire payload. Plain Go slices ([]T), maps (map[K]V with string or integer keys), and pointers
// (*T) are allowed because components are mutated directly in place via *T without a Set barrier.
// Unserializable kinds (chan, func, [unsafe.Pointer], interfaces, uintptr, complex, unexported-only
// structs, recursive pointer/slice/map cycles, and broken custom codecs) are rejected at
// registration.
func validateType(t reflect.Type) error {
	return checkType(t, false)
}

// validateComponentType is validateType plus a check for unexported fields. A snapshot stores only
// exported fields, so an unexported one would silently reset to zero on every restore.
func validateComponentType(t reflect.Type) error {
	return checkType(t, true)
}

func checkType(t reflect.Type, rejectUnexported bool) error {
	c := typeCheck{visiting: map[reflect.Type]int{}, rejectUnexported: rejectUnexported}
	c.field(t, t.Name(), 0)

	errs := make([]error, len(c.problems))
	for i, p := range c.problems {
		errs[i] = eris.Errorf("%s (%s) %s; %s", p.path, p.typ, p.reason, p.fix)
	}

	return errors.Join(errs...)
}

type fieldProblem struct {
	path        string
	typ         reflect.Type
	reason, fix string
}

// typeCheck walks a type the way a snapshot encodes it, collecting every field it cannot store.
type typeCheck struct {
	visiting map[reflect.Type]int // types on the current path, with the mutable depth at entry
	problems []fieldProblem

	// rejectUnexported reports unexported fields that are neither embedded nor tagged `msgpack:"-"`.
	rejectUnexported bool
}

func (c *typeCheck) report(path string, t reflect.Type, reason, fix string) {
	c.problems = append(c.problems, fieldProblem{path: path, typ: t, reason: reason, fix: fix})
}

func (c *typeCheck) field(t reflect.Type, path string, mutDepth int) {
	if knownValueType(t) {
		return
	}

	if enterDepth, inStack := c.visiting[t]; inStack {
		// Cycles passing only through persistent immutable.Slice / immutable.Map are strictly
		// finite trees; cycles crossing any mutable Go pointer, slice, or map can form runtime
		// reference cycles that stack-overflow snapshot encoding.
		if mutDepth > enterDepth {
			c.report(path, t, reasonRecursiveType, fixRecursiveType)
		}

		return
	}

	c.visiting[t] = mutDepth
	defer delete(c.visiting, t)

	if elem, ok := immutable.SliceElem(t); ok {
		c.field(elem, path+"[]", mutDepth)
		return
	}

	if key, value, ok := immutable.MapTypes(t); ok {
		c.field(key, path+"{key}", mutDepth)
		c.field(value, path+"{value}", mutDepth)

		return
	}

	if hasCodec(t) {
		if f, ok := embeddedCodec(t); ok {
			c.report(path+"."+f.Name, f.Type, reasonEmbeddedCodec, fixEmbeddedCodec)
		} else if reason, fix := codecProblem(t); reason != "" {
			c.report(path, t, reason, fix)
		}

		return
	}

	switch t.Kind() { //nolint:exhaustive // Scalars and strings are stored as they are.
	case reflect.Array:
		c.field(t.Elem(), path+"[]", mutDepth)
	case reflect.Slice:
		c.field(t.Elem(), path+"[]", mutDepth+1)
	case reflect.Pointer:
		c.field(t.Elem(), path, mutDepth+1)
	case reflect.Map:
		if !validMapKey(t.Key()) {
			c.report(path, t, reasonMapKey, fixMapKey)
		} else {
			c.field(t.Key(), path+"{key}", mutDepth+1)
		}

		c.field(t.Elem(), path+"{value}", mutDepth+1)
	case reflect.Struct:
		if hidesState(t) {
			c.report(path, t, reasonNotData, fixNotData)
			return
		}

		c.structFields(t, path, mutDepth)
	case reflect.Interface:
		if t.NumMethod() > 0 {
			c.report(path, t, reasonNotData, fixNotData)
			return
		}

		c.report(path, t, reasonInterface, fixInterface)
	case reflect.Chan, reflect.Func, reflect.UnsafePointer:
		c.report(path, t, reasonNotData, fixNotData)
	case reflect.Uintptr, reflect.Complex64, reflect.Complex128:
		c.report(path, t, reasonUnsupported, fixUnsupported)
	}
}

func validMapKey(t reflect.Type) bool {
	switch t.Kind() { //nolint:exhaustive // Only strings and integers are valid snapshot/JSON-schema map keys.
	case reflect.String,
		reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		return true
	}

	return false
}

// structFields checks each field of struct t that a snapshot stores and, for components, reports
// each unexported field it would drop.
func (c *typeCheck) structFields(t reflect.Type, path string, mutDepth int) {
	for f := range t.Fields() {
		fieldPath := path + "." + f.Name

		if !isStored(f) {
			if c.rejectUnexported && hidesField(f) {
				c.report(fieldPath, f.Type, reasonUnexported, fixUnexported)
			}

			continue
		}

		before := len(c.problems)
		c.field(f.Type, fieldPath, mutDepth)
		// MessagePack stores an unexported embedded non-struct under its type name, but a restore
		// cannot write to it. An embedded struct is fine: its exported fields are written directly.
		if len(c.problems) == before && f.Anonymous && !f.IsExported() && f.Type.Kind() != reflect.Struct {
			c.report(fieldPath, f.Type, reasonUnexportedEmbedded, fixUnexportedEmbedded)
		}
	}
}

// hasCodec reports whether t encodes or decodes itself rather than field by field. A pointer or
// interface only forwards to what it holds, so the walk judges those by their kind.
func hasCodec(t reflect.Type) bool {
	if t.Kind() == reflect.Pointer || t.Kind() == reflect.Interface {
		return false
	}

	return encodesItself(t) || encodesOnlyByPointer(t) || decodesItself(t)
}

func codecProblem(t reflect.Type) (string, string) {
	switch {
	case encodesOnlyByPointer(t):
		return reasonPointerEncoder, fixPointerEncoder
	case encodesItself(t) != decodesItself(t):
		return reasonOneSidedCodec, fixOneSidedCodec
	}

	return "", ""
}

func embeddedCodec(t reflect.Type) (reflect.StructField, bool) {
	if t.Kind() != reflect.Struct {
		return reflect.StructField{}, false
	}

	enc, encodes := encoderMethod(t)

	dec, decodes := decoderMethod(t)
	for f := range t.Fields() {
		if !f.Anonymous {
			continue
		}

		if (encodes && hasMethod(f.Type, enc)) || (decodes && hasMethod(reflect.PointerTo(f.Type), dec)) {
			return f, true
		}
	}

	return reflect.StructField{}, false
}

func hasMethod(t reflect.Type, name string) bool {
	if t.Kind() == reflect.Pointer && t.Elem().Kind() == reflect.Pointer {
		t = t.Elem()
	}

	_, ok := t.MethodByName(name)

	return ok
}

func knownValueType(t reflect.Type) bool {
	switch t {
	case reflect.TypeFor[time.Time](), reflect.TypeFor[netip.Addr](),
		reflect.TypeFor[netip.AddrPort](), reflect.TypeFor[netip.Prefix]():
		return true
	}

	return false
}

const (
	reasonInterface      = "is an interface, so a snapshot restore cannot recover its concrete Go type"
	reasonMapKey         = "map key must be a string or integer so snapshots and introspection stay deterministic"
	reasonNotData        = "is not data, so a snapshot cannot store it"
	reasonUnsupported    = "cannot be encoded in a snapshot"
	reasonPointerEncoder = "has its encoding method only on a pointer, so a snapshot cannot call it on a stored copy"
	reasonOneSidedCodec  = "encodes or decodes itself but not both, so a restore cannot read back what a snapshot wrote"
	reasonEmbeddedCodec  = "is embedded, so its own codec stores the whole struct as that one value and drops any " +
		"field beside it"
	reasonUnexportedEmbedded = "is embedded with an unexported type, so a snapshot stores it but a restore " +
		"cannot write it back"
	reasonRecursiveType = "forms a recursive type cycle that can overflow snapshot encoding"
	reasonUnexported    = "is unexported, so a snapshot drops it and a restore resets it to zero"

	fixInterface   = "use the concrete type it holds; if it varies, add a tag field and one field per variant"
	fixMapKey      = "use a string or integer key type"
	fixNotData     = "store an ID or enum that the code can rebuild the behavior from"
	fixUnsupported = "store a scalar, string, or struct of those; a complex number becomes two float64 " +
		"fields, and an address means nothing after a restore"
	fixPointerEncoder     = "give the encoding method a value receiver; the decoding method keeps its pointer receiver"
	fixOneSidedCodec      = "implement the matching method too, such as DecodeMsgpack beside EncodeMsgpack"
	fixEmbeddedCodec      = "give it a field name"
	fixUnexportedEmbedded = "give it an exported field name, or export its type"
	fixRecursiveType      = "store flat entity IDs or indices instead of self-referential pointers, slices, or maps"
	fixUnexported         = "export it, or tag it `msgpack:\"-\"` if a restore may reset it"
)

// hidesState reports whether struct t keeps state only in fields a snapshot drops, such as
// [sync.Mutex], so it is behavior rather than data.
func hidesState(t reflect.Type) bool {
	if len(storedFields(t)) > 0 {
		return false
	}

	for f := range t.Fields() {
		if hidesField(f) {
			return true
		}
	}

	return false
}

// hidesField reports whether f holds state that a snapshot drops without being told to: an
// unexported, non-embedded field not tagged `msgpack:"-"`. The blank field and msgpack's _msgpack
// options field hold no state.
func hidesField(f reflect.StructField) bool {
	return !f.IsExported() && !f.Anonymous && !skippedByTag(f) && f.Name != "_" && f.Name != "_msgpack"
}

// storedFields returns the fields of struct t that a snapshot stores.
func storedFields(t reflect.Type) []reflect.StructField {
	var fields []reflect.StructField

	for f := range t.Fields() {
		if isStored(f) {
			fields = append(fields, f)
		}
	}

	return fields
}

// isStored reports whether MessagePack encodes f: exported or embedded, and not tagged `msgpack:"-"`.
func isStored(f reflect.StructField) bool {
	return (f.IsExported() || f.Anonymous) && !skippedByTag(f)
}

func skippedByTag(f reflect.StructField) bool {
	return strings.Split(f.Tag.Get("msgpack"), ",")[0] == "-"
}
