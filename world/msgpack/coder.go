package msgpack

import (
	"cmp"
	"fmt"
	"reflect"
	"slices"
	"unsafe"
)

type coderKind uint8

const (
	kBool coderKind = iota + 1
	kInt8
	kInt16
	kInt32
	kInt64
	kInt
	kUint8
	kUint16
	kUint32
	kUint64
	kUint
	kFloat32
	kFloat64
	kString
	kBytes
	kStruct
	kSlice
	kArray
	kMap
)

type fieldPlan struct {
	name string
	off  uintptr
	c    *Coder
}

// Coder is a boot-compiled MessagePack positional-array encoder/decoder for one Go type.
// A Coder is immutable once compiled and safe for concurrent use.
type Coder struct {
	kind    coderKind
	typ     reflect.Type
	size    uintptr
	fields  []fieldPlan
	elem    *Coder
	key     *Coder
	arrLen  int
	hasRef  bool
	hasMaps bool
}

// Compile compiles a MessagePack positional-array Coder for Go type t.
func Compile(t reflect.Type) (*Coder, error) {
	return compileType(t, 0)
}

// Type returns the Go type this Coder handles.
func (c *Coder) Type() reflect.Type {
	return c.typ
}

// HasRefFields reports whether values of this type contain any slice or map (reference fields
// that could be mutated via aliasing without calling Set/Mut).
func (c *Coder) HasRefFields() bool {
	return c.hasRef
}

// Append encodes the value at ptr (which must point to a value of [Coder.Type]) onto dst.
func (c *Coder) Append(dst []byte, ptr unsafe.Pointer) []byte {
	return c.encodePtr(dst, ptr)
}

// Encode encodes v (pointer to [Coder.Type] or value of [Coder.Type]) and returns the bytes.
func (c *Coder) Encode(v any) ([]byte, error) {
	rv := reflect.ValueOf(v)
	if !rv.IsValid() {
		return nil, fmt.Errorf("%w: nil value", ErrUnsupportedType)
	}

	if rv.Kind() == reflect.Pointer && rv.Type().Elem() == c.typ && !rv.IsNil() {
		return c.encodePtr(nil, rv.UnsafePointer()), nil
	}

	if rv.Type() != c.typ {
		return nil, fmt.Errorf("%w: got %s, want %s", ErrUnsupportedType, rv.Type(), c.typ)
	}

	box := reflect.New(c.typ)
	box.Elem().Set(rv)

	return c.encodePtr(nil, box.UnsafePointer()), nil
}

// Decode decodes a complete MessagePack value from src into ptr (which must point to a zeroed
// or reusable value of [Coder.Type]).
func (c *Coder) Decode(src []byte, ptr unsafe.Pointer) error {
	r := NewReader(src)
	return c.DecodeFrom(&r, ptr)
}

// DecodeFrom decodes one MessagePack value from r into ptr.
func (c *Coder) DecodeFrom(r *Reader, ptr unsafe.Pointer) error {
	return c.decodePtr(r, ptr)
}

// DecodeAny decodes src into a freshly allocated pointer to [Coder.Type] and returns it as any.
func (c *Coder) DecodeAny(src []byte) (any, error) {
	box := reflect.New(c.typ)
	if err := c.Decode(src, box.UnsafePointer()); err != nil {
		return nil, err
	}

	return box.Elem().Interface(), nil
}

// EqualPtr reports whether the two values at a and b encode to identical MessagePack bytes.
func (c *Coder) EqualPtr(a, b unsafe.Pointer) bool {
	ba := c.encodePtr(nil, a)
	bb := c.encodePtr(nil, b)

	return slices.Equal(ba, bb)
}

// InitMaps initializes any nil maps inside the value at ptr.
func (c *Coder) InitMaps(ptr unsafe.Pointer) {
	if !c.hasMaps {
		return
	}

	c.initZeroMaps(ptr)
}

func compileType(t reflect.Type, depth int) (*Coder, error) {
	if depth > MaxDepth {
		return nil, ErrMaxDepth
	}

	if t == nil {
		return nil, fmt.Errorf("%w: nil type", ErrUnsupportedType)
	}

	if scalar, ok := scalarKind(t.Kind()); ok {
		return &Coder{kind: scalar, typ: t, size: t.Size()}, nil
	}

	switch t.Kind() { //nolint:exhaustive // scalars handled above; all remaining kinds rejected below
	case reflect.Slice:
		return compileSlice(t, depth)
	case reflect.Array:
		return compileArray(t, depth)
	case reflect.Map:
		return compileMap(t, depth)
	case reflect.Struct:
		return compileStruct(t, depth)
	default:
		return nil, fmt.Errorf("%w: %s (%s)", ErrUnsupportedType, t, t.Kind())
	}
}

func scalarKind(k reflect.Kind) (coderKind, bool) {
	switch k { //nolint:exhaustive // non-scalar kinds return false
	case reflect.Bool:
		return kBool, true
	case reflect.Int8:
		return kInt8, true
	case reflect.Int16:
		return kInt16, true
	case reflect.Int32:
		return kInt32, true
	case reflect.Int64:
		return kInt64, true
	case reflect.Int:
		return kInt, true
	case reflect.Uint8:
		return kUint8, true
	case reflect.Uint16:
		return kUint16, true
	case reflect.Uint32:
		return kUint32, true
	case reflect.Uint64:
		return kUint64, true
	case reflect.Uint:
		return kUint, true
	case reflect.Float32:
		return kFloat32, true
	case reflect.Float64:
		return kFloat64, true
	case reflect.String:
		return kString, true
	default:
		return 0, false
	}
}

func compileSlice(t reflect.Type, depth int) (*Coder, error) {
	if t.Elem().Kind() == reflect.Uint8 {
		return &Coder{kind: kBytes, typ: t, size: t.Size(), hasRef: true}, nil
	}

	elem, err := compileType(t.Elem(), depth+1)
	if err != nil {
		return nil, err
	}

	return &Coder{kind: kSlice, typ: t, size: t.Size(), elem: elem, hasRef: true}, nil
}

func compileArray(t reflect.Type, depth int) (*Coder, error) {
	elem, err := compileType(t.Elem(), depth+1)
	if err != nil {
		return nil, err
	}

	return &Coder{
		kind:    kArray,
		typ:     t,
		size:    t.Size(),
		elem:    elem,
		arrLen:  t.Len(),
		hasRef:  elem.hasRef,
		hasMaps: elem.hasMaps,
	}, nil
}

func compileMap(t reflect.Type, depth int) (*Coder, error) {
	if !isSyncKeyKind(t.Key().Kind()) {
		return nil, fmt.Errorf("%w: map key %s must be integer or string", ErrUnsupportedType, t.Key())
	}

	kc, err := compileType(t.Key(), depth+1)
	if err != nil {
		return nil, err
	}

	vc, err := compileType(t.Elem(), depth+1)
	if err != nil {
		return nil, err
	}

	return &Coder{
		kind:    kMap,
		typ:     t,
		size:    t.Size(),
		key:     kc,
		elem:    vc,
		hasRef:  true,
		hasMaps: true,
	}, nil
}

func compileStruct(t reflect.Type, depth int) (*Coder, error) {
	n := t.NumField()
	fields := make([]fieldPlan, 0, n)

	var hasRef, hasMaps bool

	for i := range n {
		f := t.Field(i)
		if !f.IsExported() {
			return nil, fmt.Errorf("%w: unexported field %s.%s", ErrUnsupportedType, t, f.Name)
		}

		fc, err := compileType(f.Type, depth+1)
		if err != nil {
			return nil, fmt.Errorf("%s.%s: %w", t, f.Name, err)
		}

		hasRef = hasRef || fc.hasRef
		hasMaps = hasMaps || fc.hasMaps
		fields = append(fields, fieldPlan{name: f.Name, off: f.Offset, c: fc})
	}

	return &Coder{
		kind:    kStruct,
		typ:     t,
		size:    t.Size(),
		fields:  fields,
		hasRef:  hasRef,
		hasMaps: hasMaps,
	}, nil
}

func isSyncKeyKind(k reflect.Kind) bool {
	switch k { //nolint:exhaustive // only ordered integer and string keys are valid
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64,
		reflect.String:
		return true
	default:
		return false
	}
}

func sortReflectKeys(keys []reflect.Value) {
	if len(keys) <= 1 {
		return
	}

	switch keys[0].Kind() { //nolint:exhaustive // map keys are validated by isSyncKeyKind
	case reflect.String:
		slices.SortFunc(keys, func(a, b reflect.Value) int { return cmp.Compare(a.String(), b.String()) })
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		slices.SortFunc(keys, func(a, b reflect.Value) int { return cmp.Compare(a.Int(), b.Int()) })
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		slices.SortFunc(keys, func(a, b reflect.Value) int { return cmp.Compare(a.Uint(), b.Uint()) })
	}
}
