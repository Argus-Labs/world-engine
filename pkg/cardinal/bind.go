package cardinal

import (
	"fmt"
	"reflect"
	"strings"

	"github.com/rotisserie/eris"
)

// autoBindable is implemented by value receivers of handle and query types so World.RegisterSystem
// and TestWorld.RunSystem can populate zero-valued exported fields automatically from the world's
// already-registered types without mixing pointer and value receivers. bindFromWorld returns the
// handle bound from w for a zero receiver. For a populated receiver it returns nil, after checking
// that the receiver belongs to w and matches tag.
type autoBindable interface {
	bindFromWorld(w *World, tag string) any
}

// Why a zero handle or query cannot be bound where it sits; see bindSystem.
const (
	notBoundUnexported = "unexported handle fields are not bound; export the field, populate it before " +
		"RegisterSystem, or tag it `cardinal:\"-\"`"
	notBoundContainer = "handles in slices, arrays, and maps are not bound; populate them before " +
		"RegisterSystem or tag the field `cardinal:\"-\"`"
	notBoundNilEmbedded = "embedded pointer is nil; set it before RegisterSystem, embed the struct by value, " +
		"or tag the field `cardinal:\"-\"`"
)

// bindSystem populates every zero-valued handle and query field of s from w. It binds exported
// fields of s and of the structs s holds by value, named or embedded, and follows non-nil embedded
// pointers. It does not follow named pointer fields, and skips unexported fields of structs
// declared outside the system's package. Already-populated fields are left untouched,
// but each must belong to w and match its field's struct tag, or bindSystem panics.
//
// Any other zero handle or query in s would panic on the first tick, so bindSystem panics instead,
// naming the system and field: one in an unexported field, in a slice, array, or map, in a value
// (non-pointer) system, or behind a nil embedded pointer. Fields tagged `cardinal:"-"` are skipped.
// Registration remains explicit: if a handle's component, command, event, or system event was not
// registered on w, binding panics immediately with the system and field name.
func bindSystem(w *World, s System) {
	v := reflect.ValueOf(s)
	if !v.IsValid() {
		return
	}

	declared := v.Type()
	if declared.Kind() == reflect.Pointer {
		declared = declared.Elem()
	}

	b := systemBinder{
		w:       w,
		sysType: v.Type(),
		pkgPath: declared.PkgPath(),
		holds:   make(map[reflect.Type]bool),
		visited: make(map[visitKey]struct{}),
	}

	if v.Kind() == reflect.Pointer {
		if !v.IsNil() {
			b.walk(v.Elem(), "", "", "")
		}

		return
	}

	// Walk an addressable copy so handle can check populated unexported fields.
	addressable := reflect.New(v.Type()).Elem()
	addressable.Set(v)
	b.walk(addressable, "", "", fmt.Sprintf(
		"fields of a value system cannot be set; pass a pointer (&%s{}) to RegisterSystem so Cardinal "+
			"can bind it, or populate the field", v.Type().Name()))
}

// systemBinder walks one system value for bindSystem.
type systemBinder struct {
	w       *World
	sysType reflect.Type
	pkgPath string                // Package declaring the system; see walkStruct
	holds   map[reflect.Type]bool // Memoized holdsHandle results
	visited map[visitKey]struct{} // Pointers, slices, and maps already walked, so cycles end
}

type visitKey struct {
	typ reflect.Type
	ptr uintptr
	len int
}

// walk binds or checks every handle and query in v, found at path. tag is the `cardinal` struct
// tag of the field holding v. notBound is empty where a zero handle may be bound, and otherwise
// says why it cannot be.
func (b *systemBinder) walk(v reflect.Value, path, tag, notBound string) {
	t := v.Type()
	if !b.holdsHandle(t) {
		return
	}

	if isHandleType(t) {
		b.handle(v, path, tag, notBound)

		return
	}

	switch v.Kind() { //nolint:exhaustive // Only composite kinds can hold a handle without a pointer.
	case reflect.Struct:
		b.walkStruct(v, path, notBound)
	case reflect.Array, reflect.Slice:
		if v.Kind() == reflect.Slice && !b.visit(v) {
			return
		}

		for i := range v.Len() {
			b.walk(v.Index(i), fmt.Sprintf("%s[%d]", path, i), tag, notBoundContainer)
		}
	case reflect.Map:
		if !b.visit(v) {
			return
		}

		for iter := v.MapRange(); iter.Next(); {
			elemPath := fmt.Sprintf("%s[%v]", path, iter.Key())
			b.walk(iter.Key(), elemPath, tag, notBoundContainer)
			b.walk(iter.Value(), elemPath, tag, notBoundContainer)
		}
	}
}

func (b *systemBinder) walkStruct(v reflect.Value, path, notBound string) {
	t := v.Type()
	for i := range t.NumField() {
		f := t.Field(i)

		tag := f.Tag.Get("cardinal")
		if tag == "-" {
			continue
		}

		fieldPath := f.Name
		if path != "" {
			fieldPath = path + "." + f.Name
		}

		// Unexported fields declared in another package, such as an embedded *World's own handles,
		// belong to that package and are neither bound nor checked.
		if !f.IsExported() && f.PkgPath != b.pkgPath {
			continue
		}

		fieldNotBound := notBound
		if fieldNotBound == "" && !f.IsExported() && !f.Anonymous {
			fieldNotBound = notBoundUnexported
		}

		fv := v.Field(i)
		if f.Anonymous && fv.Kind() == reflect.Pointer {
			b.walkEmbeddedPointer(fv, fieldPath, fieldNotBound)

			continue
		}

		b.walk(fv, fieldPath, tag, fieldNotBound)
	}
}

// walkEmbeddedPointer walks the value behind an embedded pointer, whose fields are promoted into
// the system and so are bound like fields embedded by value.
func (b *systemBinder) walkEmbeddedPointer(v reflect.Value, path, notBound string) {
	if !b.holdsHandle(v.Type().Elem()) {
		return
	}

	if v.IsNil() {
		b.fail(path, notBoundNilEmbedded)
	}

	if b.visit(v) {
		b.walk(v.Elem(), path, "", notBound)
	}
}

// handle binds the zero handle or query v, or checks that a populated one belongs to b.w and
// matches its tag.
func (b *systemBinder) handle(v reflect.Value, path, tag, notBound string) {
	if notBound == "" && !v.CanSet() {
		notBound = notBoundUnexported
	}

	if notBound != "" && v.IsZero() {
		b.fail(path, notBound)
	}

	// reflect will not call methods on a value read from an unexported field, so read a populated
	// one, which bindFromWorld only checks, through its address.
	if v.CanAddr() {
		v = reflect.NewAt(v.Type(), v.Addr().UnsafePointer()).Elem()
	}

	if !v.CanInterface() {
		return // An entry of a map in an unexported field has no address; it is left unchecked.
	}

	bindable, _ := reflect.TypeAssert[autoBindable](v)
	if bound := b.bindField(bindable, tag, path); bound != nil {
		v.Set(reflect.ValueOf(bound))
	}
}

func (b *systemBinder) bindField(bindable autoBindable, tag, path string) any {
	defer func() {
		if r := recover(); r != nil {
			b.fail(path, r)
		}
	}()

	return bindable.bindFromWorld(b.w, tag)
}

func (b *systemBinder) fail(path string, reason any) {
	panic(eris.Errorf("cardinal: binding %v.%s: %v", b.sysType, path, reason))
}

// visit reports whether v, a pointer, slice, or map, has not been walked yet, and marks it walked.
func (b *systemBinder) visit(v reflect.Value) bool {
	key := visitKey{typ: v.Type(), ptr: v.Pointer()}
	if v.Kind() == reflect.Slice {
		key.len = v.Len()
	}

	if _, seen := b.visited[key]; seen {
		return false
	}

	b.visited[key] = struct{}{}

	return true
}

// holdsHandle reports whether a value of type t can hold a handle or query that walk would reach.
func (b *systemBinder) holdsHandle(t reflect.Type) bool {
	held, ok := b.holds[t]
	if !ok {
		held = typeHoldsHandle(t, make(map[reflect.Type]bool))
		b.holds[t] = held
	}

	return held
}

// typeHoldsHandle searches the types reachable from t without following a pointer, except an
// embedded one. seen ends the search at recursive types such as `type T struct{ Kids []T }`.
func typeHoldsHandle(t reflect.Type, seen map[reflect.Type]bool) bool {
	if seen[t] {
		return false
	}

	seen[t] = true

	if isHandleType(t) {
		return true
	}

	switch t.Kind() { //nolint:exhaustive // Only composite kinds can hold a handle without a pointer.
	case reflect.Struct:
		for f := range t.Fields() {
			ft := f.Type
			if f.Anonymous && ft.Kind() == reflect.Pointer {
				ft = ft.Elem()
			}

			if typeHoldsHandle(ft, seen) {
				return true
			}
		}
	case reflect.Array, reflect.Slice:
		return typeHoldsHandle(t.Elem(), seen)
	case reflect.Map:
		return typeHoldsHandle(t.Key(), seen) || typeHoldsHandle(t.Elem(), seen)
	}

	return false
}

// isHandleType reports whether t is a handle or query type that bindSystem binds.
func isHandleType(t reflect.Type) bool {
	return t.Implements(reflect.TypeFor[autoBindable]())
}

// parseQueryTag validates the `cardinal:"..."` struct tag on a query field and reports whether
// `exact` was requested.
func parseQueryTag(tag string) bool {
	if tag == "" {
		return false
	}

	exact := false

	for part := range strings.SplitSeq(tag, ",") {
		part = strings.TrimSpace(part)
		switch part {
		case "":
		case "exact":
			exact = true
		default:
			panic(eris.Errorf("unknown cardinal struct tag option %q on query (supported: exact)", part))
		}
	}

	return exact
}

// errForeignHandle reports a field populated with a handle or query of another world, which the
// system would read and write instead of its own.
var errForeignHandle = eris.New("field holds a handle or query from a different world; leave it zero so " +
	"RegisterSystem binds it from this world")

// requireSameWorld panics with errForeignHandle unless a populated handle belongs to the world
// binding it.
func requireSameWorld(same bool) {
	if !same {
		panic(errForeignHandle)
	}
}

// requirePopulatedQuery panics unless a populated query belongs to w, whose state is ws, and is
// Exact when its field is tagged `cardinal:"exact"`. The query is kept as is, so the tag cannot be
// applied to it.
func requirePopulatedQuery(w *World, ws *ecsState, tagExact, exact bool) {
	requireSameWorld(ws == w.state)

	if tagExact && !exact {
		panic(eris.New("populated query is not Exact but its field is tagged `cardinal:\"exact\"`; " +
			"call Exact() on it or remove the tag"))
	}
}

func rejectHandleTag(tag string) {
	if tag != "" {
		panic(eris.Errorf("unsupported cardinal struct tag %q on handle field", tag))
	}
}
