package wiregen

import (
	"fmt"
	"go/types"
	"reflect"

	"github.com/argus-labs/world-engine/world/wire"
)

// describe returns the description of a Go type. where says where the type is registered.
func (l *loader) describe(t types.Type, where string) (*wire.TypeDesc, error) {
	if found, ok := l.descs.At(t).(*wire.TypeDesc); ok {
		return found, nil
	}

	desc := &wire.TypeDesc{}
	// Entered before its parts are described: a struct may hold itself through a List or a Map.
	l.descs.Set(t, desc)
	l.source.types[desc] = t

	named, isNamed := types.Unalias(t).(*types.Named)
	if isNamed {
		if special, err := l.special(desc, named, where); special || err != nil {
			return desc, err
		}

		desc.Name = named.Obj().Name()
		if named.Obj().Pkg() != nil {
			desc.PkgPath, desc.PkgName = named.Obj().Pkg().Path(), named.Obj().Pkg().Name()
		}

		if named.TypeArgs().Len() > 0 {
			// As reflect names an instantiated type; Build refuses it.
			desc.Name += "[...]"
		}

		if pkg := named.Obj().Pkg(); pkg != nil && named.Obj().Parent() != pkg.Scope() {
			return nil, fmt.Errorf("%w: %s: %s is declared inside a function; declare it at package level",
				ErrSource, where, named.Obj().Name())
		}
	}

	return desc, l.describeUnderlying(desc, t.Underlying(), where)
}

// special recognises the types the wire treats by name: Entity, Fixed, List and Map.
func (l *loader) special(desc *wire.TypeDesc, named *types.Named, where string) (bool, error) {
	obj := named.Origin().Obj()
	if obj.Pkg() == nil {
		return false, nil
	}

	var err error

	switch path, name := obj.Pkg().Path(), obj.Name(); {
	case path == wire.CorePkgPath() && name == nameEntity:
		desc.Kind, desc.Special = reflect.Uint64, wire.SpecialEntity
		desc.PkgPath, desc.Name, desc.PkgName = path, name, obj.Pkg().Name()
	case path == wire.FixedPkgPath() && name == nameFixed && isBasic(named.Underlying(), types.Int64):
		desc.Kind, desc.Special = reflect.Int64, wire.SpecialFixed
		desc.PkgPath, desc.Name, desc.PkgName = path, name, obj.Pkg().Name()
	case path == wire.ImmutablePkgPath() && name == nameList && named.TypeArgs().Len() == 1:
		desc.Kind, desc.Special = reflect.Struct, wire.SpecialList
		desc.Elem, err = l.describe(named.TypeArgs().At(0), where)
	case path == wire.ImmutablePkgPath() && name == nameMap && named.TypeArgs().Len() == 2:
		desc.Kind, desc.Special = reflect.Struct, wire.SpecialMap

		if desc.Key, err = l.describe(named.TypeArgs().At(0), where); err == nil {
			desc.Elem, err = l.describe(named.TypeArgs().At(1), where)
		}
	default:
		return false, nil
	}

	return true, err
}

func isBasic(t types.Type, kind types.BasicKind) bool {
	basic, ok := t.(*types.Basic)
	return ok && basic.Kind() == kind
}

func (l *loader) describeUnderlying(desc *wire.TypeDesc, under types.Type, where string) error {
	var err error

	switch u := under.(type) {
	case *types.Basic:
		desc.Kind = basicKind(u)
		if desc.Kind == reflect.Invalid {
			return fmt.Errorf("%w: %s: a registered type holds %s, which did not type-check", ErrSource, where, u)
		}
	case *types.Array:
		desc.Kind, desc.Len = reflect.Array, int(u.Len())
		desc.Elem, err = l.describe(u.Elem(), where)
	case *types.Struct:
		desc.Kind = reflect.Struct
		desc.Fields = make([]wire.FieldDesc, 0, u.NumFields())

		for f := range u.Fields() {
			fieldDesc, fieldErr := l.describe(f.Type(), where)
			if fieldErr != nil {
				return fieldErr
			}

			desc.Fields = append(desc.Fields, wire.FieldDesc{Name: f.Name(), Exported: f.Exported(), Type: fieldDesc})
		}
	case *types.Slice:
		desc.Kind = reflect.Slice
	case *types.Map:
		desc.Kind = reflect.Map
	case *types.Pointer:
		desc.Kind = reflect.Pointer
	case *types.Interface:
		desc.Kind = reflect.Interface
	case *types.Chan:
		desc.Kind = reflect.Chan
	case *types.Signature:
		desc.Kind = reflect.Func
	default:
		return fmt.Errorf("%w: %s: unsupported type %s", ErrSource, where, under)
	}

	return err
}

func basicKind(b *types.Basic) reflect.Kind {
	switch b.Kind() { //nolint:exhaustive // untyped kinds cannot be the type of a field
	case types.Bool:
		return reflect.Bool
	case types.Int:
		return reflect.Int
	case types.Int8:
		return reflect.Int8
	case types.Int16:
		return reflect.Int16
	case types.Int32:
		return reflect.Int32
	case types.Int64:
		return reflect.Int64
	case types.Uint:
		return reflect.Uint
	case types.Uint8:
		return reflect.Uint8
	case types.Uint16:
		return reflect.Uint16
	case types.Uint32:
		return reflect.Uint32
	case types.Uint64:
		return reflect.Uint64
	case types.Uintptr:
		return reflect.Uintptr
	case types.Float32:
		return reflect.Float32
	case types.Float64:
		return reflect.Float64
	case types.Complex64:
		return reflect.Complex64
	case types.Complex128:
		return reflect.Complex128
	case types.String:
		return reflect.String
	case types.UnsafePointer:
		return reflect.UnsafePointer
	default:
		return reflect.Invalid
	}
}
