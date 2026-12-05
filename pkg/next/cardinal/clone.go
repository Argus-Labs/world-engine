package cardinal

import "reflect"

// cloner is an optional fast path for reference-containing components or singletons
// to clone themselves without reflection during savepoint recording.
type cloner[T any] interface {
	Clone() T
}

// typeHasRefs reports whether t contains any slice, map, pointer, chan, func, or interface
// fields whose underlying backing storage could be mutated through a shallow struct copy.
func typeHasRefs(t reflect.Type) bool {
	switch t.Kind() {
	case reflect.Slice, reflect.Map, reflect.Pointer, reflect.Chan, reflect.Func, reflect.Interface,
		reflect.UnsafePointer:
		return true
	case reflect.Array:
		return typeHasRefs(t.Elem())
	case reflect.Struct:
		for f := range t.Fields() {
			if typeHasRefs(f.Type) {
				return true
			}
		}

		return false
	case reflect.Bool, reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr,
		reflect.Float32, reflect.Float64, reflect.Complex64, reflect.Complex128, reflect.String,
		reflect.Invalid:
		return false
	}

	return false
}

// cloneValue returns a deep copy of v when hasRefs is true, or v directly for plain value types.
func cloneValue[T any](v T, hasRefs bool) T {
	if !hasRefs {
		return v
	}

	if c, ok := any(v).(cloner[T]); ok {
		return c.Clone()
	}

	cloned := deepCopyReflect(reflect.ValueOf(v))
	if !cloned.IsValid() {
		var zero T
		return zero
	}

	out, ok := reflect.TypeAssert[T](cloned)
	if !ok {
		return v
	}

	return out
}

func deepCopyReflect(v reflect.Value) reflect.Value {
	if !v.IsValid() {
		return v
	}

	switch v.Kind() {
	case reflect.Slice:
		return deepCopySlice(v)
	case reflect.Map:
		return deepCopyMap(v)
	case reflect.Pointer:
		if v.IsNil() {
			return v
		}

		cp := reflect.New(v.Type().Elem())
		cp.Elem().Set(deepCopyReflect(v.Elem()))

		return cp
	case reflect.Array:
		return deepCopyArray(v)
	case reflect.Struct:
		return deepCopyStruct(v)
	case reflect.Interface:
		if v.IsNil() {
			return v
		}

		return deepCopyReflect(v.Elem())
	case reflect.Bool, reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr,
		reflect.Float32, reflect.Float64, reflect.Complex64, reflect.Complex128, reflect.String,
		reflect.Chan, reflect.Func, reflect.UnsafePointer, reflect.Invalid:
		return v
	}

	return v
}

func deepCopySlice(v reflect.Value) reflect.Value {
	if v.IsNil() {
		return v
	}

	cp := reflect.MakeSlice(v.Type(), v.Len(), v.Len())
	for i := range v.Len() {
		cp.Index(i).Set(deepCopyReflect(v.Index(i)))
	}

	return cp
}

func deepCopyMap(v reflect.Value) reflect.Value {
	if v.IsNil() {
		return v
	}

	cp := reflect.MakeMapWithSize(v.Type(), v.Len())
	iter := v.MapRange()

	for iter.Next() {
		cp.SetMapIndex(deepCopyReflect(iter.Key()), deepCopyReflect(iter.Value()))
	}

	return cp
}

func deepCopyArray(v reflect.Value) reflect.Value {
	cp := reflect.New(v.Type()).Elem()
	for i := range v.Len() {
		cp.Index(i).Set(deepCopyReflect(v.Index(i)))
	}

	return cp
}

func deepCopyStruct(v reflect.Value) reflect.Value {
	cp := reflect.New(v.Type()).Elem()
	cp.Set(v)

	for i := range v.NumField() {
		f := v.Field(i)
		if cp.Field(i).CanSet() && typeHasRefs(f.Type()) {
			cp.Field(i).Set(deepCopyReflect(f))
		}
	}

	return cp
}
