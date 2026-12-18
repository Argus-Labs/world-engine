package wire

import (
	"fmt"
	"reflect"
	"sync"
	"unsafe"

	"github.com/argus-labs/world-engine/world"
)

// RowCodec is a [world.Codec].
var _ world.Codec = (*RowCodec)(nil)

// RowCodec encodes, decodes and compares values of one registered type through pointers. It is the
// type-erased codec, for code that has a pointer and a [world.SchemaEntry] and no Go type: the
// world itself, once [Catalog.Codecs] are bound to it, frame builders and the snapshot codec. A
// catalog holds one per registered type.
//
// The pointers must point at values of [RowCodec.Type]. A RowCodec is safe for concurrent use.
type RowCodec struct {
	typ       reflect.Type
	generated bool
	appendTo  func(b []byte, p unsafe.Pointer) []byte
	// decode reads the fields r holds into the zero value at p, leaving any error in r.
	decode func(r *Reader, p unsafe.Pointer)
	equal  func(a, b unsafe.Pointer) bool
	zero   func(p unsafe.Pointer)
}

// Type returns the Go type the codec handles.
func (c *RowCodec) Type() reflect.Type {
	return c.typ
}

// Generated reports whether the codec is generated code, and not built from reflection.
func (c *RowCodec) Generated() bool {
	return c.generated
}

// Append appends the encoding of the value at p to b. A generated codec allocates nothing beyond
// growing b.
func (c *RowCodec) Append(b []byte, p unsafe.Pointer) []byte {
	return c.appendTo(b, p)
}

// Decode replaces the value at p with the one encoded in b. It accepts any valid proto3 encoding
// of the type and returns an error wrapping [ErrMalformed] for anything else; the value at p is
// then unspecified. Strings and collections in the result are copies: b may be reused. Every map
// the value holds is allocated, even one the input left out: an empty map is not written.
func (c *RowCodec) Decode(b []byte, p unsafe.Pointer) error {
	return c.decodeFrom(NewReader(b), p)
}

// DecodeStored is Decode for bytes this package's encoder wrote and something kept, such as a
// snapshot's rows. It does not require strings to be valid UTF-8, so that a value comes back as
// it was, whatever it held: the encoder writes any string, and a game may hold one cut in the
// middle of a character. Everything else is checked as Decode checks it, and a value nested
// deeper than [MaxDepth] is still an error.
//
// It is not for bytes from outside the process: what a client sends goes through Decode.
func (c *RowCodec) DecodeStored(b []byte, p unsafe.Pointer) error {
	return c.decodeFrom(newLaxReader(b), p)
}

// Provide a reader to the indirect decode call without a heap allocation
// for every scalar row. Release the payload and any error before reuse.
var readers sync.Pool //nolint:gochecknoglobals // scratch shared by all codecs

func (c *RowCodec) decodeFrom(src Reader, p unsafe.Pointer) error {
	r, ok := readers.Get().(*Reader)
	if !ok {
		r = new(Reader)
	}

	*r = src

	c.zero(p)
	c.decode(r, p)

	err := r.Err()
	*r = Reader{}
	readers.Put(r)

	return err
}

// Equal reports whether the values at a and b are the same, as the core compares rows: bit for
// bit, except that every NaN is one value. Positive and negative zero differ. Two values are
// equal exactly when they encode to the same bytes. A generated codec allocates nothing.
func (c *RowCodec) Equal(a, b unsafe.Pointer) bool {
	return c.equal(a, b)
}

// Codec is the codec of the registered type T.
type Codec[T any] struct {
	row *RowCodec
}

// CodecFor returns the catalog's codec for the registered type T.
func CodecFor[T any](c *Catalog) (Codec[T], error) {
	entry, ok := c.ByType(reflect.TypeFor[T]())
	if !ok {
		return Codec[T]{}, fmt.Errorf("%w: %s is not a registered type", ErrSchema, reflect.TypeFor[T]())
	}

	return Codec[T]{row: entry.Codec}, nil
}

// Row returns the type-erased codec.
func (c Codec[T]) Row() *RowCodec {
	return c.row
}

// Append appends the encoding of v to b.
func (c Codec[T]) Append(b []byte, v *T) []byte {
	return c.row.appendTo(b, unsafe.Pointer(v))
}

// Decode replaces *v with the value encoded in b.
func (c Codec[T]) Decode(b []byte, v *T) error {
	return c.row.Decode(b, unsafe.Pointer(v))
}

// Equal reports whether a and b are the same value: see [RowCodec.Equal].
func (c Codec[T]) Equal(a, b *T) bool {
	return c.row.equal(unsafe.Pointer(a), unsafe.Pointer(b))
}

// Generated is one codec that `world gen` emitted, as a package's WireCodecs function lists them.
// [Bind] takes them through [WithCodecs]; every registered type must have one.
type Generated struct {
	fingerprint uint64
	codec       *RowCodec
}

// GeneratedCodec wraps the functions `world gen` emitted for the registered type T. fingerprint
// is the lock's fingerprint of the type when the code was generated: Bind refuses a codec whose
// fingerprint is not the lock's, which is how stale generated code is caught. The decoder
// borrows its reader for the duration of the call.
//
// The functions must produce what the reflection codec does, byte for byte: FRAME.md gives the
// rules. In particular appendTo writes a map's entries in the order of [SortedKeys], and decode,
// which starts from the zero value, leaves no map nil: it makes every map the input left out, in
// nested structs and arrays, slice elements and map values too.
func GeneratedCodec[T any](
	fingerprint uint64,
	appendTo func(b []byte, v *T) []byte,
	decode func(r *Reader, v *T),
	equal func(a, b *T) bool,
) Generated {
	return Generated{
		fingerprint: fingerprint,
		codec: &RowCodec{
			typ:       reflect.TypeFor[T](),
			generated: true,
			appendTo:  func(b []byte, p unsafe.Pointer) []byte { return appendTo(b, (*T)(p)) },
			decode:    func(r *Reader, p unsafe.Pointer) { decode(r, (*T)(p)) },
			equal:     func(a, b unsafe.Pointer) bool { return equal((*T)(a), (*T)(b)) },
			zero: func(p unsafe.Pointer) {
				var zero T

				*(*T)(p) = zero
			},
		},
	}
}

// Type returns the Go type the generated codec handles.
func (g Generated) Type() reflect.Type {
	return g.codec.typ
}

// rowCodec returns the reflection codec of a registered type as a RowCodec.
func (c *coder) rowCodec() *RowCodec {
	return &RowCodec{
		typ:      c.typ,
		appendTo: c.appendBody,
		decode:   c.decodeBody,
		equal:    c.equal,
		zero:     func(p unsafe.Pointer) { reflect.NewAt(c.typ, p).Elem().SetZero() },
	}
}
