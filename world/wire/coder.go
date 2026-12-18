package wire

import (
	"cmp"
	"fmt"
	"reflect"
	"slices"
	"unsafe"
)

// A coder encodes, decodes and compares values of one Go type through pointers. Coders are the
// reflection-built codec: one is compiled per type when a catalog is bound, from the type's
// description and the field numbers the lock pins. Scalars, strings, structs, arrays and slices
// are read straight from memory; a map is walked with reflection. Generated codecs exist so that
// hot paths need none of this.
type coder struct {
	kind coderKind
	typ  reflect.Type
	// size is the size of the Go value.
	size uintptr
	// name is a struct's wire name.
	name string
	// fields are a struct's fields in field-number order, which is the order they are written in.
	fields []coderField
	// elem is the element type of a list or array, or a map's value type. key is a map's key type.
	elem *coder
	key  *coder
	// n is an array's length.
	n int
	// maps is set when the value holds a map outside any slice or map: in itself, in a struct
	// field or in an array element. A decoder allocates each such map that the input left nil.
	maps bool
}

type coderKind uint8

const (
	coderBool coderKind = iota + 1
	coderSint
	coderUint
	coderFloat32
	coderFloat64
	coderString
	coderEntity
	coderFixed
	coderStruct
	coderList
	coderArray
	coderMap
	coderByteList
	coderByteArray
)

type coderField struct {
	num  uint32
	off  uintptr
	name string
	c    *coder
}

// collection reports whether the coder is for a list, array or map: what protobuf cannot nest
// directly inside another collection, so it travels wrapped in a message there.
func (c *coder) collection() bool {
	return c.kind == coderList || c.kind == coderArray || c.kind == coderMap
}

// packable reports whether a list or array of this type is written as one packed field.
func (c *coder) packable() bool {
	switch c.kind {
	case coderBool, coderSint, coderUint, coderFloat32, coderFloat64, coderEntity, coderFixed:
		return true
	case coderString, coderStruct, coderList, coderArray, coderMap, coderByteList, coderByteArray:
		return false
	}

	return false
}

// coderCompiler builds coders from the types' descriptions and the lock, one per struct wire
// name. The lock says which wire name each struct field holds, so the compiler walks the
// description of a value and its type in the lock side by side.
type coderCompiler struct {
	lock    *Lock
	structs map[string]*coder
}

func newCoderCompiler(lock *Lock) *coderCompiler {
	return &coderCompiler{
		lock:    lock,
		structs: make(map[string]*coder),
	}
}

// registered returns the coder of a registered type. A registered type that is not a struct is
// coded as a message whose one field holds the value.
func (cc *coderCompiler) registered(decl Decl) (*coder, error) {
	if isStruct(decl.Type) {
		return cc.compileStruct(decl.Type, decl.Name)
	}

	locked, ok := cc.lock.Type(decl.Name)
	if !ok {
		return nil, fmt.Errorf("%w: %s is not in the lock", ErrLockMismatch, decl.Name)
	}

	field, ok := locked.Field(valueField)
	if !ok {
		return nil, fmt.Errorf("%w: %s.%s is not in the lock", ErrLockMismatch, decl.Name, valueField)
	}

	value, err := cc.compile(decl.Type, field.Type)
	if err != nil {
		return nil, err
	}

	return &coder{
		kind: coderStruct, typ: decl.Type.Go, size: decl.Type.Go.Size(), name: decl.Name,
		fields: []coderField{{num: field.Number, name: valueField, c: value}}, maps: value.maps,
	}, nil
}

// compile returns the coder of the type d, which the lock spells ref.
func (cc *coderCompiler) compile(d *TypeDesc, ref TypeRef) (*coder, error) {
	if d.Go == nil {
		return nil, fmt.Errorf("%w: a type description has no Go type", ErrSchema)
	}

	if ref.Kind == RefStruct {
		if !isStruct(d) {
			return nil, fmt.Errorf("%w: %s is not the struct %s", ErrLockMismatch, d.Go, ref.Name)
		}

		return cc.compileStruct(d, ref.Name)
	}

	c := &coder{typ: d.Go, size: d.Go.Size()}

	if err := cc.fill(c, d, ref); err != nil {
		return nil, err
	}

	return c, nil
}

func (cc *coderCompiler) compileStruct(d *TypeDesc, name string) (*coder, error) {
	if c, ok := cc.structs[name]; ok {
		return c, nil
	}

	locked, ok := cc.lock.Type(name)
	if !ok {
		return nil, fmt.Errorf("%w: %s is not in the lock", ErrLockMismatch, name)
	}

	// Entered before its fields are compiled: a struct may hold itself through a slice or a map.
	c := &coder{kind: coderStruct, typ: d.Go, size: d.Go.Size(), name: name}
	cc.structs[name] = c

	for i := range d.Fields {
		f := &d.Fields[i]
		if f.Name == "_" || (f.Type.Kind == reflect.Array && f.Type.Len == 0) {
			continue
		}

		pinned, pinnedOK := locked.Field(f.Name)
		if !pinnedOK {
			return nil, fmt.Errorf("%w: %s.%s is not in the lock", ErrLockMismatch, name, f.Name)
		}

		fc, err := cc.compile(f.Type, pinned.Type)
		if err != nil {
			return nil, err
		}

		// A struct holds itself only through a slice or a map, which maps does not look into, so
		// the coder of a field that is a struct or an array is complete here.
		c.maps = c.maps || fc.maps
		c.fields = append(c.fields, coderField{num: pinned.Number, off: f.Offset, name: f.Name, c: fc})
	}

	slices.SortFunc(c.fields, func(x, y coderField) int { return cmp.Compare(x.num, y.num) })

	return c, nil
}

// fill sets the kind and parts of the coder of a type that is not a struct.
func (cc *coderCompiler) fill(c *coder, d *TypeDesc, ref TypeRef) error {
	switch d.Special {
	case SpecialEntity:
		c.kind = coderEntity
		return nil
	case SpecialFixed:
		c.kind = coderFixed
		return nil
	case NotSpecial:
	}

	var err error

	switch d.Kind { //nolint:exhaustive // scalars are handled below
	case reflect.Slice:
		if ref.Kind == RefBytes {
			c.kind = coderByteList
			return nil
		}

		c.kind = coderList
		c.elem, err = cc.compileElem(d.Elem, ref.Elem)

		return err
	case reflect.Array:
		c.n = d.Len
		if ref.Kind == RefBytes {
			c.kind = coderByteArray
			return nil
		}

		c.kind = coderArray
		if c.elem, err = cc.compileElem(d.Elem, ref.Elem); err != nil {
			return err
		}

		c.maps = c.elem.maps

		return nil
	case reflect.Map:
		c.kind, c.maps = coderMap, true
		if c.key, err = cc.compileElem(d.Key, ref.Key); err != nil {
			return err
		}

		c.elem, err = cc.compileElem(d.Elem, ref.Elem)

		return err
	}

	c.kind, err = scalarCoderKind(d.Kind)

	return err
}

// compileElem compiles the element, key or value type d of a collection, which the lock spells
// ref.
func (cc *coderCompiler) compileElem(d *TypeDesc, ref *TypeRef) (*coder, error) {
	if ref == nil {
		return nil, fmt.Errorf("%w: the lock has no element type for %s", ErrLockMismatch, d.Go)
	}

	return cc.compile(d, *ref)
}

func scalarCoderKind(k reflect.Kind) (coderKind, error) {
	switch k { //nolint:exhaustive // Build has already rejected every other kind
	case reflect.Bool:
		return coderBool, nil
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return coderSint, nil
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		return coderUint, nil
	case reflect.Float32:
		return coderFloat32, nil
	case reflect.Float64:
		return coderFloat64, nil
	case reflect.String:
		return coderString, nil
	default:
		return 0, fmt.Errorf("%w: kind %s has no coder", ErrSchema, k)
	}
}

// Integer fields are read and written through pointers by their size.
const (
	size8  = 1
	size16 = 2
	size32 = 4
)

func loadSint(p unsafe.Pointer, size uintptr) int64 {
	switch size {
	case size8:
		return int64(*(*int8)(p))
	case size16:
		return int64(*(*int16)(p))
	case size32:
		return int64(*(*int32)(p))
	default:
		return *(*int64)(p)
	}
}

func loadUint(p unsafe.Pointer, size uintptr) uint64 {
	switch size {
	case size8:
		return uint64(*(*uint8)(p))
	case size16:
		return uint64(*(*uint16)(p))
	case size32:
		return uint64(*(*uint32)(p))
	default:
		return *(*uint64)(p)
	}
}

// storeSint reads a signed integer of the given size from r into p, checking that it fits.
func storeSint(r *Reader, raw uint64, p unsafe.Pointer, size uintptr) {
	switch size {
	case size8:
		*(*int8)(p) = sintOf[int8](r, raw)
	case size16:
		*(*int16)(p) = sintOf[int16](r, raw)
	case size32:
		*(*int32)(p) = sintOf[int32](r, raw)
	default:
		*(*int64)(p) = sintOf[int64](r, raw)
	}
}

func storeUint(r *Reader, raw uint64, p unsafe.Pointer, size uintptr) {
	switch size {
	case size8:
		*(*uint8)(p) = uintOf[uint8](r, raw)
	case size16:
		*(*uint16)(p) = uintOf[uint16](r, raw)
	case size32:
		*(*uint32)(p) = uintOf[uint32](r, raw)
	default:
		*(*uint64)(p) = uintOf[uint64](r, raw)
	}
}
