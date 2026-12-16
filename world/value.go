package world

import (
	"fmt"
	"reflect"

	"github.com/argus-labs/world-engine/pkg/immutable"
)

// List is the only variable-length list a state or message type may hold.
type List[T any] = immutable.Slice[T]

// Map is the only lookup table a state or message type may hold. It iterates in key order.
type Map[K immutable.Key, V any] = immutable.Map[K, V]

// ListOf returns a List holding a copy of items.
func ListOf[T any](items ...T) List[T] {
	return immutable.SliceOf(items...)
}

// checkValueClosed reports the first field path of t that holds something a state or message type
// may not hold. A value-closed type is built only from bool, integers, floats, strings, arrays,
// structs, List and Map, so copying a value copies everything it means.
//
// Every field must also be exported, at any depth. A codec that works through reflection cannot
// read an unexported field, so a snapshot or a frame would silently drop what it holds.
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
		return notClosed(path, t, "a raw slice; use world.List")
	case reflect.Map:
		return notClosed(path, t, "a raw map; use world.Map")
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
		fieldPath := path + "." + f.Name

		// What a field holds is checked before whether it is exported, so a type that holds a
		// pointer is reported as not value-closed wherever the pointer sits.
		if err := closedWalk(f.Type, fieldPath, seen); err != nil {
			return err
		}

		// A blank field is padding: it holds no state, and comparing and hashing skip it.
		if !f.IsExported() && f.Name != "_" {
			return fmt.Errorf("%w: %w: %s (%s)", ErrInvalidType, ErrUnexportedStateField, fieldPath, f.Type.String())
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
