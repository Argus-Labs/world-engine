package cardinal

import (
	"fmt"
	"reflect"

	"github.com/argus-labs/world-engine/pkg/immutable"
)

// checkValueClosed reports the first field path of t that holds something a state or message type
// may not hold. A value-closed type is built only from bool, integers, floats, strings, arrays,
// structs, List and Map, so copying a value copies everything it means.
func checkValueClosed(t reflect.Type) error {
	return closedWalk(t, t.String(), make(map[reflect.Type]struct{}))
}

func closedWalk(t reflect.Type, path string, seen map[reflect.Type]struct{}) error {
	switch t.Kind() {
	case reflect.Bool,
		reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64,
		reflect.Float32, reflect.Float64, reflect.String:
		return nil
	case reflect.Array:
		return closedWalk(t.Elem(), path+"[]", seen)
	case reflect.Struct:
		return closedWalkStruct(t, path, seen)
	case reflect.Slice:
		return notClosed(path, t, "a raw slice; use cardinal.List")
	case reflect.Map:
		return notClosed(path, t, "a raw map; use cardinal.Map")
	case reflect.Pointer, reflect.UnsafePointer:
		return notClosed(path, t, "a pointer")
	case reflect.Interface:
		return notClosed(path, t, "an interface")
	case reflect.Chan:
		return notClosed(path, t, "a channel")
	case reflect.Func:
		return notClosed(path, t, "a func")
	case reflect.Uintptr, reflect.Complex64, reflect.Complex128, reflect.Invalid:
		return notClosed(path, t, "not a supported scalar")
	}

	return notClosed(path, t, "not a supported kind")
}

func closedWalkStruct(t reflect.Type, path string, seen map[reflect.Type]struct{}) error {
	// A List or Map may hold the type that holds it, as in a tree, so a type is walked once.
	if _, ok := seen[t]; ok {
		return nil
	}

	seen[t] = struct{}{}

	if elem, ok := immutable.SliceElem(t); ok {
		return closedWalk(elem, path+"[]", seen)
	}

	if _, value, ok := immutable.MapTypes(t); ok {
		return closedWalk(value, path+"[]", seen)
	}

	for f := range t.Fields() {
		if err := closedWalk(f.Type, path+"."+f.Name, seen); err != nil {
			return err
		}
	}

	return nil
}

func notClosed(path string, t reflect.Type, what string) error {
	return fmt.Errorf("%w: %w: %s is %s (%s)", ErrInvalidType, ErrNotValueClosed, path, what, t.String())
}

// validateRegistered checks the rules every registered state or message type follows.
func validateRegistered(t reflect.Type, kind Kind) error {
	if t.Kind() == reflect.Pointer {
		return fmt.Errorf("%w: %s %s must be a value type, not a pointer", ErrInvalidType, kind, t.String())
	}

	if t.Name() == "" {
		return fmt.Errorf("%w: %s %s must be a named type", ErrInvalidType, kind, t.String())
	}

	return checkValueClosed(t)
}
