package world

import (
	"fmt"
	"reflect"
)

const skipStructTag = "-"

type structRegistrable interface {
	registerStructField(reg *Registry, tagName string) any
}

// RegisterStruct registers all exported [Command], [Event], and [Input] handle fields on target
// (a non-nil pointer to a struct), recursing into embedded structs and non-nil embedded struct
// pointers, and populates each field in place.
//
// Each field's wire name defaults to the payload type's Go name for [Command] and [Event], and
// "host." + type name for [Input]. A struct tag `world:"custom.Name"` overrides the wire name,
// and `world:"-"` skips the field (or embedded struct). Validation errors are recorded on reg
// without panicking.
func RegisterStruct(reg *Registry, target any) {
	if reg == nil {
		return
	}

	if target == nil {
		reg.fail(fmt.Errorf("%w: RegisterStruct target is nil", ErrInvalidConfig))
		return
	}

	rv := reflect.ValueOf(target)
	if rv.Kind() != reflect.Pointer {
		reg.fail(fmt.Errorf("%w: RegisterStruct target %T must be a pointer to a struct", ErrInvalidConfig, target))
		return
	}

	if rv.IsNil() {
		reg.fail(fmt.Errorf("%w: RegisterStruct target %T is nil", ErrInvalidConfig, target))
		return
	}

	elem := rv.Elem()
	if elem.Kind() != reflect.Struct {
		reg.fail(fmt.Errorf("%w: RegisterStruct target %T must point to a struct", ErrInvalidConfig, target))
		return
	}

	visited := map[uintptr]bool{rv.Pointer(): true}
	worldPkgPath := reflect.TypeFor[Registry]().PkgPath()

	registerStructValue(reg, elem, worldPkgPath, visited)
}

// RegisterStruct registers all exported [Command], [Event], and [Input] handle fields on target.
// See [RegisterStruct] for wire naming, struct tags, embedded struct recursion, and error handling.
func (r *Registry) RegisterStruct(target any) {
	RegisterStruct(r, target)
}

func registerStructValue(reg *Registry, rv reflect.Value, worldPkgPath string, visited map[uintptr]bool) {
	rt := rv.Type()

	for i := range rt.NumField() {
		sf := rt.Field(i)
		tag := sf.Tag.Get("world")

		if tag == skipStructTag {
			continue
		}

		fv := rv.Field(i)

		if sf.IsExported() && fv.CanSet() && fv.CanInterface() && fv.Type().PkgPath() == worldPkgPath {
			if handle, ok := reflect.TypeAssert[structRegistrable](fv); ok {
				populated := reflect.ValueOf(handle.registerStructField(reg, tag))
				if populated.Type() == fv.Type() {
					fv.Set(populated)
					continue
				}
			}
		}

		if !sf.Anonymous {
			continue
		}

		registerEmbeddedField(reg, fv, worldPkgPath, visited)
	}
}

func registerEmbeddedField(reg *Registry, fv reflect.Value, worldPkgPath string, visited map[uintptr]bool) {
	switch fv.Kind() { //nolint:exhaustive // only embedded structs and struct pointers are recursed
	case reflect.Struct:
		registerStructValue(reg, fv, worldPkgPath, visited)
	case reflect.Pointer:
		if fv.IsNil() || fv.Type().Elem().Kind() != reflect.Struct {
			return
		}

		ptr := fv.Pointer()
		if visited[ptr] {
			return
		}

		visited[ptr] = true
		registerStructValue(reg, fv.Elem(), worldPkgPath, visited)
	}
}
