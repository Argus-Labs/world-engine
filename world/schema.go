package world

import (
	"fmt"
	"reflect"
	"strings"
)

// Kind is the kind of a registration.
type Kind string

// Kinds of registration.
const (
	KindTable   Kind = "table"
	KindVar     Kind = "var"
	KindTimers  Kind = "timers"
	KindOutbox  Kind = "outbox"
	KindCommand Kind = "command"
	KindInput   Kind = "input"
	KindEvent   Kind = "event"
)

// SchemaEntry describes one registered type and the options it was registered with. Entries are
// fixed when [New] returns; the pointers a [ChangeSet] carries stay valid for the world's life.
type SchemaEntry struct {
	// Name is the explicit wire name, such as "player.State".
	Name string
	Kind Kind
	Type reflect.Type
	// Visibility applies to tables and vars.
	Visibility Visibility
	// Senders is the sender kinds accepted for a command or an input.
	Senders Senders
	// PerWorld is set for a var or timer store that survives a reset of the run, and for every
	// outbox.
	PerWorld bool
	// HasRefFields is set when Type holds a slice or a map at any depth. A replicated table or var
	// of such a type is compared by its encoded bytes at every commit, since a write through an
	// aliased slice or map is invisible to a dirty flag.
	HasRefFields bool

	// codec is the bound codec, or nil.
	codec Codec
	// fallback is the reflective codec, used when no codec is bound.
	fallback Codec
}

// Codec returns the codec bound for the entry's type, or nil when none is.
func (e *SchemaEntry) Codec() Codec {
	return e.codec
}

// enc returns the codec the world encodes the entry's values with: the bound one, or the
// reflective fallback.
func (e *SchemaEntry) enc() Codec {
	if e.codec != nil {
		return e.codec
	}

	return e.fallback
}

// Schema returns every registered type, in registration order, with the options it was
// registered with.
func (w *World) Schema() []SchemaEntry {
	out := make([]SchemaEntry, len(w.schema))
	for i, entry := range w.schema {
		out[i] = *entry
	}

	return out
}

// errorf wraps sentinel with a formatted explanation.
func errorf(sentinel error, format string, args ...any) error {
	return fmt.Errorf("%w: %s", sentinel, fmt.Sprintf(format, args...))
}

// validName reports whether name is two or more identifiers joined by dots, such as "player.State".
func validName(name string) bool {
	parts := strings.Split(name, ".")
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

func validIdent(s string) bool {
	if s == "" {
		return false
	}

	for i, r := range s {
		switch {
		case r == '_', r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z':
		case r >= '0' && r <= '9' && i > 0:
		default:
			return false
		}
	}

	return true
}

// checkType reports whether values of t can travel on the wire, and whether t holds a slice or a
// map at any depth. Allowed are bools, integers, floats, strings, fixed arrays, structs whose
// fields are all exported, slices, and maps keyed by an integer or a string type, of allowed types
// all the way down. Pointers, interfaces, channels, funcs, complex numbers and unexported fields
// are not.
func checkType(t reflect.Type) (bool, error) {
	c := typeChecker{seen: make(map[reflect.Type]bool)}

	refs, err := c.check(t, t.String())
	if err != nil {
		return false, fmt.Errorf("%w: %w", ErrInvalidType, err)
	}

	return refs, nil
}

type typeChecker struct {
	// seen holds the struct types checked or being checked, and whether they hold references.
	seen map[reflect.Type]bool
}

func (c *typeChecker) check(t reflect.Type, path string) (bool, error) {
	switch t.Kind() {
	case reflect.Bool, reflect.String, reflect.Float32, reflect.Float64,
		reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		return false, nil
	case reflect.Array:
		return c.check(t.Elem(), path+"[]")
	case reflect.Slice:
		_, err := c.check(t.Elem(), path+"[]")
		return true, err
	case reflect.Map:
		if !isKeyKind(t.Key().Kind()) {
			return false, fmt.Errorf("%s has map key %s: want an integer or a string type", path, t.Key())
		}

		_, err := c.check(t.Elem(), path+"[key]")

		return true, err
	case reflect.Struct:
		return c.checkStruct(t, path)
	case reflect.Invalid, reflect.Uintptr, reflect.Complex64, reflect.Complex128, reflect.Chan, reflect.Func,
		reflect.Interface, reflect.Pointer, reflect.UnsafePointer:
	}

	return false, fmt.Errorf("%s is a %s", path, t.Kind())
}

func (c *typeChecker) checkStruct(t reflect.Type, path string) (bool, error) {
	if refs, ok := c.seen[t]; ok {
		// A type that contains itself does so through a slice or a map, which is a reference.
		return refs, nil
	}

	c.seen[t] = true

	refs := false

	for field := range t.Fields() {
		if !field.IsExported() {
			return false, fmt.Errorf("%s has unexported field %s", path, field.Name)
		}

		fieldRefs, err := c.check(field.Type, path+"."+field.Name)
		if err != nil {
			return false, err
		}

		refs = refs || fieldRefs
	}

	c.seen[t] = refs

	return refs, nil
}

func isKeyKind(k reflect.Kind) bool {
	switch k {
	case reflect.String, reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		return true
	case reflect.Invalid, reflect.Bool, reflect.Uintptr, reflect.Float32, reflect.Float64, reflect.Complex64,
		reflect.Complex128, reflect.Array, reflect.Chan, reflect.Func, reflect.Interface, reflect.Map,
		reflect.Pointer, reflect.Slice, reflect.Struct, reflect.UnsafePointer:
	}

	return false
}
