package world

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"math"
	"reflect"
	"slices"
	"unsafe"
)

// Codec encodes and decodes values of one registered type. A host binds the generated wire codecs
// through [Options.Codecs] or [World.BindCodecs], which is how the world encodes without importing
// the wire package.
//
// With a codec bound, events, timers and outbox messages are encoded into bytes the moment they
// are emitted, set or posted, so reusing the value afterwards cannot reach what was queued; and a
// replicated table or var whose type holds a slice or a map is compared by its encoding at every
// commit. Without one the world uses a reflective codec of its own to the same effect.
type Codec interface {
	// Append appends the encoding of the value at ptr to dst and returns the extended slice.
	Append(dst []byte, ptr unsafe.Pointer) []byte
	// Decode decodes src into the value at ptr, replacing it. Every map is allocated, even an empty
	// one, so decoded state never holds a nil map.
	Decode(src []byte, ptr unsafe.Pointer) error
}

// BindCodecs binds codecs by Go type. A type that is not registered is ignored, so a host may pass
// codecs for nested types too. It must be called before the world first ticks, runs Do or loads
// state, and returns [ErrStarted] after.
func (w *World) BindCodecs(codecs map[reflect.Type]Codec) error {
	if w.started {
		return ErrStarted
	}

	w.bindCodecs(codecs)

	return nil
}

func (w *World) bindCodecs(codecs map[reflect.Type]Codec) {
	for _, entry := range w.schema {
		if codec, ok := codecs[entry.Type]; ok && codec != nil {
			entry.codec = codec
		}
	}
}

// encode appends the encoding of *v to dst with entry's codec.
func encode[T any](entry *SchemaEntry, dst []byte, v *T) []byte {
	return entry.enc().Append(dst, unsafe.Pointer(v))
}

// decode decodes src into a new T with entry's codec. The bytes are ones the world encoded, so a
// failure is a codec bug.
func decode[T any](entry *SchemaEntry, src []byte) T {
	var v T
	if err := entry.enc().Decode(src, unsafe.Pointer(&v)); err != nil {
		panic(fmt.Sprintf("world: %s: decoding what its codec encoded: %v", entry.Name, err))
	}

	return v
}

// boxed decodes src into a new value of entry.Type and boxes it.
func boxed(entry *SchemaEntry, src []byte) (any, error) {
	v := reflect.New(entry.Type)
	if err := entry.enc().Decode(src, v.UnsafePointer()); err != nil {
		return nil, err
	}

	return v.Elem().Interface(), nil
}

// deepCopy copies the value at src to dst, both of entry.Type. A value that holds slices or maps
// goes through the codec, so that the copy shares no storage with the original.
func deepCopy(entry *SchemaEntry, dst, src unsafe.Pointer) error {
	if !entry.HasRefFields {
		typedCopy(entry.Type, dst, src)
		return nil
	}

	return entry.enc().Decode(entry.enc().Append(nil, src), dst)
}

func typedCopy(t reflect.Type, dst, src unsafe.Pointer) {
	reflect.NewAt(t, dst).Elem().Set(reflect.NewAt(t, src).Elem())
}

// reflectCodec is the codec of a registered type that has none bound. Its format is private to
// the world and canonical: equal values encode to equal bytes, maps in key order.
type reflectCodec struct {
	typ reflect.Type
}

func (c reflectCodec) Append(dst []byte, ptr unsafe.Pointer) []byte {
	return appendValue(dst, reflect.NewAt(c.typ, ptr).Elem())
}

func (c reflectCodec) Decode(src []byte, ptr unsafe.Pointer) error {
	d := decoder{src: src}

	d.value(reflect.NewAt(c.typ, ptr).Elem())

	switch {
	case d.err != nil:
		return d.err
	case len(d.src) != 0:
		return fmt.Errorf("%w: %d trailing bytes", ErrInvalidPayload, len(d.src))
	default:
		return nil
	}
}

func appendValue(dst []byte, v reflect.Value) []byte {
	switch v.Kind() {
	case reflect.Bool:
		if v.Bool() {
			return append(dst, 1)
		}

		return append(dst, 0)
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return binary.AppendVarint(dst, v.Int())
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		return binary.AppendUvarint(dst, v.Uint())
	case reflect.Float32:
		return binary.LittleEndian.AppendUint32(dst, math.Float32bits(float32(v.Float())))
	case reflect.Float64:
		return binary.LittleEndian.AppendUint64(dst, math.Float64bits(v.Float()))
	case reflect.String:
		dst = binary.AppendUvarint(dst, uint64(v.Len())) //nolint:gosec // G115: a length is non-negative.
		return append(dst, v.String()...)
	case reflect.Array:
		for i := range v.Len() {
			dst = appendValue(dst, v.Index(i))
		}
	case reflect.Slice:
		dst = binary.AppendUvarint(dst, uint64(v.Len())) //nolint:gosec // G115: a length is non-negative.
		for i := range v.Len() {
			dst = appendValue(dst, v.Index(i))
		}
	case reflect.Map:
		return appendMap(dst, v)
	case reflect.Struct:
		for _, field := range v.Fields() {
			dst = appendValue(dst, field)
		}
	case reflect.Invalid, reflect.Uintptr, reflect.Complex64, reflect.Complex128, reflect.Chan, reflect.Func,
		reflect.Interface, reflect.Pointer, reflect.UnsafePointer:
		panic("world: reflective codec given a " + v.Kind().String())
	}

	return dst
}

// appendMap appends a map's entries in the order of their encoded keys, so that equal maps encode
// to equal bytes.
func appendMap(dst []byte, v reflect.Value) []byte {
	type pair struct{ key, val []byte }

	pairs := make([]pair, 0, v.Len())
	for iter := v.MapRange(); iter.Next(); {
		pairs = append(pairs, pair{key: appendValue(nil, iter.Key()), val: appendValue(nil, iter.Value())})
	}

	slices.SortFunc(pairs, func(a, b pair) int { return bytes.Compare(a.key, b.key) })

	dst = binary.AppendUvarint(dst, uint64(len(pairs)))
	for _, p := range pairs {
		dst = append(append(dst, p.key...), p.val...)
	}

	return dst
}

// decoder reads what appendValue wrote. Its first error sticks.
type decoder struct {
	src []byte
	err error
}

func (d *decoder) fail(what string) {
	if d.err == nil {
		d.err = fmt.Errorf("%w: truncated or malformed %s", ErrInvalidPayload, what)
	}

	d.src = nil
}

func (d *decoder) uvarint() uint64 {
	n, size := binary.Uvarint(d.src)
	if size <= 0 {
		d.fail("varint")
		return 0
	}

	d.src = d.src[size:]

	return n
}

// length reads a length that cannot exceed the bytes left, since every element takes one or more.
func (d *decoder) length() int {
	n := d.uvarint()
	if n > uint64(len(d.src)) {
		d.fail("length")
		return 0
	}

	return int(n) //nolint:gosec // G115: n is at most len(d.src).
}

func (d *decoder) fixed(n int) []byte {
	if len(d.src) < n {
		d.fail("fixed-width value")
		return make([]byte, n)
	}

	b := d.src[:n]
	d.src = d.src[n:]

	return b
}

func (d *decoder) value(v reflect.Value) {
	if d.err != nil {
		return
	}

	switch v.Kind() {
	case reflect.Bool:
		v.SetBool(d.fixed(1)[0] != 0)
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		n, size := binary.Varint(d.src)
		if size <= 0 {
			d.fail("varint")
			return
		}

		d.src = d.src[size:]

		v.SetInt(n)
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		v.SetUint(d.uvarint())
	case reflect.Float32:
		v.SetFloat(float64(math.Float32frombits(binary.LittleEndian.Uint32(d.fixed(4)))))
	case reflect.Float64:
		v.SetFloat(math.Float64frombits(binary.LittleEndian.Uint64(d.fixed(8))))
	case reflect.String:
		v.SetString(string(d.fixed(d.length())))
	case reflect.Array:
		for i := range v.Len() {
			d.value(v.Index(i))
		}
	case reflect.Slice:
		d.slice(v)
	case reflect.Map:
		d.mapValue(v)
	case reflect.Struct:
		for _, field := range v.Fields() {
			d.value(field)
		}
	case reflect.Invalid, reflect.Uintptr, reflect.Complex64, reflect.Complex128, reflect.Chan, reflect.Func,
		reflect.Interface, reflect.Pointer, reflect.UnsafePointer:
		panic("world: reflective codec given a " + v.Kind().String())
	}
}

func (d *decoder) slice(v reflect.Value) {
	n := d.length()
	if n == 0 {
		v.SetZero()
		return
	}

	s := reflect.MakeSlice(v.Type(), n, n)
	for i := range n {
		d.value(s.Index(i))
	}

	v.Set(s)
}

func (d *decoder) mapValue(v reflect.Value) {
	n := d.length()
	m := reflect.MakeMapWithSize(v.Type(), n)
	key := reflect.New(v.Type().Key()).Elem()
	val := reflect.New(v.Type().Elem()).Elem()

	for range n {
		d.value(key)
		d.value(val)
		m.SetMapIndex(key, val)
	}

	v.Set(m)
}
