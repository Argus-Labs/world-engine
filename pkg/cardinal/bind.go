package cardinal

import (
	"reflect"
	"strings"

	"github.com/rotisserie/eris"
)

// autoBindable is implemented by value receivers of handle and query types so World.RegisterSystem
// and TestWorld.RunSystem can populate zero-valued exported fields automatically from the world's
// already-registered types without mixing pointer and value receivers.
type autoBindable interface {
	bindFromWorld(w *World, tag string) any
}

// bindSystem populates every zero-valued exported handle/query field on s from w.
// Already-populated fields are left untouched. Registration remains explicit: if a handle's
// component, command, event, or system event was not registered on w, binding panics immediately
// with the system and field name.
func bindSystem(w *World, s System) {
	v := reflect.ValueOf(s)
	if !v.IsValid() {
		return
	}

	if v.Kind() == reflect.Pointer {
		if v.IsNil() {
			return
		}

		elem := v.Elem()
		if elem.Kind() != reflect.Struct {
			return
		}

		bindStructFields(w, elem, v.Type())

		return
	}

	if v.Kind() == reflect.Struct {
		checkUnaddressableStruct(v, v.Type())
	}
}

func bindStructFields(w *World, v reflect.Value, sysType reflect.Type) {
	t := v.Type()
	for i := range t.NumField() {
		f := t.Field(i)
		fv := v.Field(i)

		tag := f.Tag.Get("cardinal")
		if tag == "-" {
			continue
		}

		if !f.IsExported() {
			if f.Anonymous && fv.Kind() == reflect.Struct && fv.CanAddr() {
				bindStructFields(w, fv, sysType)
			}

			continue
		}

		if !fv.CanSet() {
			continue
		}

		if bindable, ok := reflect.TypeAssert[autoBindable](fv); ok {
			if bound := bindField(w, bindable, tag, sysType, f.Name); bound != nil {
				fv.Set(reflect.ValueOf(bound))
			}

			continue
		}

		if f.Anonymous && fv.Kind() == reflect.Struct {
			bindStructFields(w, fv, sysType)
		}
	}
}

func bindField(w *World, bindable autoBindable, tag string, sysType reflect.Type, fieldName string) any {
	defer func() {
		if r := recover(); r != nil {
			panic(eris.Errorf("cardinal: binding %v.%s: %v", sysType, fieldName, r))
		}
	}()

	return bindable.bindFromWorld(w, tag)
}

func checkUnaddressableStruct(v reflect.Value, sysType reflect.Type) {
	autoBindableType := reflect.TypeFor[autoBindable]()

	t := v.Type()
	for i := range t.NumField() {
		f := t.Field(i)
		fv := v.Field(i)

		if f.Tag.Get("cardinal") == "-" {
			continue
		}

		if !f.IsExported() {
			if f.Anonymous && fv.Kind() == reflect.Struct {
				checkUnaddressableStruct(fv, sysType)
			}

			continue
		}

		if f.Type.Implements(autoBindableType) && fv.IsZero() {
			panic(eris.Errorf(
				"cardinal: system %v has unbound handle field %s; pass a pointer (&%s{}) to RegisterSystem "+
					"so Cardinal can auto-wire it, or populate the field manually",
				sysType, f.Name, sysType.Name(),
			))
		}

		if f.Anonymous && fv.Kind() == reflect.Struct {
			checkUnaddressableStruct(fv, sysType)
		}
	}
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

func rejectHandleTag(tag string) {
	if tag != "" {
		panic(eris.Errorf("unsupported cardinal struct tag %q on handle field", tag))
	}
}
