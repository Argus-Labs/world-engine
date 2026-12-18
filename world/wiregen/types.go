package wiregen

import (
	"fmt"
	"go/types"
	"reflect"
	"strings"

	"github.com/argus-labs/world-engine/world/wire"
)

// describe returns the description of a Go type. where says where the type is registered.
func (l *loader) describe(t types.Type, where string) (*wire.TypeDesc, error) {
	t = types.Unalias(t)

	if tp, ok := t.(*types.TypeParam); ok {
		return nil, fmt.Errorf("%w: %s: %s is a generic type parameter; register concrete types",
			ErrSource, where, tp.Obj().Name())
	}

	if found, ok := l.descs.At(t).(*wire.TypeDesc); ok {
		return found, nil
	}

	desc := &wire.TypeDesc{}
	// Entered before its parts are described: a struct may hold itself through a slice or a map.
	l.descs.Set(t, desc)
	l.source.types[desc] = t

	if named, isNamed := t.(*types.Named); isNamed {
		done, err := l.describeNamed(desc, named, where)
		if err != nil || done {
			return desc, err
		}
	}

	return desc, l.describeUnderlying(desc, t.Underlying(), where)
}

func (l *loader) describeNamed(desc *wire.TypeDesc, named *types.Named, where string) (bool, error) {
	if l.special(desc, named) {
		return true, nil
	}

	pkg := named.Obj().Pkg()
	if pkg == nil {
		return false, nil
	}

	if named.Obj().Parent() != pkg.Scope() {
		return false, fmt.Errorf("%w: %s: %s is declared inside a function; declare it at package level",
			ErrSource, where, named.Obj().Name())
	}

	desc.PkgPath, desc.PkgName, desc.Name = pkg.Path(), pkg.Name(), named.Obj().Name()

	if args := named.TypeArgs(); args.Len() > 0 {
		parts := make([]string, args.Len())
		for i := range args.Len() {
			parts[i] = types.TypeString(args.At(i), nil)
		}

		desc.Name += "[" + strings.Join(parts, ",") + "]"
	}

	return false, nil
}

// special recognises the types the wire treats by name: world.Entity and fixed.Fixed.
func (l *loader) special(desc *wire.TypeDesc, named *types.Named) bool {
	obj := named.Origin().Obj()
	if obj.Pkg() == nil {
		return false
	}

	switch path, name := obj.Pkg().Path(), obj.Name(); {
	case path == wire.CorePkgPath() && name == nameEntity:
		desc.Kind, desc.Special = reflect.Uint64, wire.SpecialEntity
		desc.PkgPath, desc.Name, desc.PkgName = path, name, obj.Pkg().Name()

		return true
	case path == wire.FixedPkgPath() && name == nameFixed && isBasic(named.Underlying(), types.Int64):
		desc.Kind, desc.Special = reflect.Int64, wire.SpecialFixed
		desc.PkgPath, desc.Name, desc.PkgName = path, name, obj.Pkg().Name()

		return true
	default:
		return false
	}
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
	case *types.Slice:
		desc.Kind = reflect.Slice
		desc.Elem, err = l.describe(u.Elem(), where)
	case *types.Map:
		desc.Kind = reflect.Map
		if desc.Key, err = l.describe(u.Key(), where); err == nil {
			desc.Elem, err = l.describe(u.Elem(), where)
		}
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
