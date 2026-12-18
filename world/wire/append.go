package wire

import (
	"cmp"
	"maps"
	"math"
	"slices"

	"google.golang.org/protobuf/encoding/protowire"
)

// The functions in this file write protobuf wire bytes. Generated codecs call them and the
// reflection codec is built on the same ones, which is what keeps the two byte-for-byte equal.
//
// There are three families. Append* writes a field of a message and writes nothing when the value
// is zero. Put* writes a field whatever its value: an element of a repeated field keeps its place,
// and a map entry always carries its key and value. Pack* writes one element of a packed field,
// with no tag.

// The one NaN the encoder writes, for each width. A NaN's sign and payload differ between
// architectures (0.0/0.0 is 0xfff8... on amd64 and 0x7ff8... on arm64), so they are not carried.
const (
	canonicalNaN32 uint32 = 0x7fc00000
	canonicalNaN64 uint64 = 0x7ff8000000000000
)

// Signed is the set of Go types that travel as sint32 or sint64.
type Signed interface {
	~int | ~int8 | ~int16 | ~int32 | ~int64
}

// Unsigned is the set of Go types that travel as uint32 or uint64.
type Unsigned interface {
	~uint | ~uint8 | ~uint16 | ~uint32 | ~uint64
}

// Float32Bits returns the bits a float32 is written with: its own, or the canonical NaN.
func Float32Bits(v float32) uint32 {
	if v != v {
		return canonicalNaN32
	}

	return math.Float32bits(v)
}

// Float64Bits returns the bits a float64 is written with: its own, or the canonical NaN.
func Float64Bits(v float64) uint64 {
	if v != v {
		return canonicalNaN64
	}

	return math.Float64bits(v)
}

// EqualFloat32 reports whether two floats are the same value on the wire: the same bits, except
// that every NaN is one value. Positive and negative zero differ.
func EqualFloat32[T ~float32](a, b T) bool {
	return Float32Bits(float32(a)) == Float32Bits(float32(b))
}

// EqualFloat64 reports whether two floats are the same value on the wire: the same bits, except
// that every NaN is one value. Positive and negative zero differ.
func EqualFloat64[T ~float64](a, b T) bool {
	return Float64Bits(float64(a)) == Float64Bits(float64(b))
}

func appendTag(b []byte, num uint32, typ protowire.Type) []byte {
	return protowire.AppendVarint(b, uint64(num)<<3|uint64(typ)) //nolint:gosec // G115: a wire type is 0 to 5
}

func tagSize(num uint32) int {
	return protowire.SizeVarint(uint64(num) << 3)
}

func putVarint(b []byte, num uint32, v uint64) []byte {
	return protowire.AppendVarint(appendTag(b, num, protowire.VarintType), v)
}

func putFixed32(b []byte, num uint32, v uint32) []byte {
	return protowire.AppendFixed32(appendTag(b, num, protowire.Fixed32Type), v)
}

func putFixed64(b []byte, num uint32, v uint64) []byte {
	return protowire.AppendFixed64(appendTag(b, num, protowire.Fixed64Type), v)
}

func boolBit[T ~bool](v T) uint64 {
	if v {
		return 1
	}

	return 0
}

// zigzag maps a signed integer to the unsigned one protobuf's sint types write.
func zigzag[T Signed](v T) uint64 {
	return protowire.EncodeZigZag(int64(v))
}

// AppendBool writes a bool field, or nothing when it is false.
func AppendBool[T ~bool](b []byte, num uint32, v T) []byte {
	if !v {
		return b
	}

	return putVarint(b, num, 1)
}

// PutBool writes a bool field.
func PutBool[T ~bool](b []byte, num uint32, v T) []byte {
	return putVarint(b, num, boolBit(v))
}

// PackBool writes one element of a packed bool field.
func PackBool[T ~bool](b []byte, v T) []byte {
	if v {
		return append(b, 1)
	}

	return append(b, 0)
}

// AppendSint writes a signed integer field as a zigzag varint, or nothing when it is zero.
func AppendSint[T Signed](b []byte, num uint32, v T) []byte {
	if v == 0 {
		return b
	}

	return putVarint(b, num, zigzag(v))
}

// PutSint writes a signed integer field as a zigzag varint.
func PutSint[T Signed](b []byte, num uint32, v T) []byte {
	return putVarint(b, num, zigzag(v))
}

// PackSint writes one element of a packed signed integer field.
func PackSint[T Signed](b []byte, v T) []byte {
	return protowire.AppendVarint(b, zigzag(v))
}

// AppendUint writes an unsigned integer field as a varint, or nothing when it is zero.
func AppendUint[T Unsigned](b []byte, num uint32, v T) []byte {
	if v == 0 {
		return b
	}

	return putVarint(b, num, uint64(v))
}

// PutUint writes an unsigned integer field as a varint.
func PutUint[T Unsigned](b []byte, num uint32, v T) []byte {
	return putVarint(b, num, uint64(v))
}

// PackUint writes one element of a packed unsigned integer field.
func PackUint[T Unsigned](b []byte, v T) []byte {
	return protowire.AppendVarint(b, uint64(v))
}

// AppendFloat32 writes a float field by its bits, or nothing when every bit is zero. Negative
// zero is written.
func AppendFloat32[T ~float32](b []byte, num uint32, v T) []byte {
	bits := Float32Bits(float32(v))
	if bits == 0 {
		return b
	}

	return putFixed32(b, num, bits)
}

// PutFloat32 writes a float field by its bits.
func PutFloat32[T ~float32](b []byte, num uint32, v T) []byte {
	return putFixed32(b, num, Float32Bits(float32(v)))
}

// PackFloat32 writes one element of a packed float field.
func PackFloat32[T ~float32](b []byte, v T) []byte {
	return protowire.AppendFixed32(b, Float32Bits(float32(v)))
}

// AppendFloat64 writes a double field by its bits, or nothing when every bit is zero. Negative
// zero is written.
func AppendFloat64[T ~float64](b []byte, num uint32, v T) []byte {
	bits := Float64Bits(float64(v))
	if bits == 0 {
		return b
	}

	return putFixed64(b, num, bits)
}

// PutFloat64 writes a double field by its bits.
func PutFloat64[T ~float64](b []byte, num uint32, v T) []byte {
	return putFixed64(b, num, Float64Bits(float64(v)))
}

// PackFloat64 writes one element of a packed double field.
func PackFloat64[T ~float64](b []byte, v T) []byte {
	return protowire.AppendFixed64(b, Float64Bits(float64(v)))
}

// AppendFixed64 writes a fixed64 field, which is how an Entity travels, or nothing when it is
// zero.
func AppendFixed64[T ~uint64](b []byte, num uint32, v T) []byte {
	if v == 0 {
		return b
	}

	return putFixed64(b, num, uint64(v))
}

// PutFixed64 writes a fixed64 field.
func PutFixed64[T ~uint64](b []byte, num uint32, v T) []byte {
	return putFixed64(b, num, uint64(v))
}

// PackFixed64 writes one element of a packed fixed64 field.
func PackFixed64[T ~uint64](b []byte, v T) []byte {
	return protowire.AppendFixed64(b, uint64(v))
}

// AppendSfixed64 writes an sfixed64 field, which is how a fixed.Fixed travels, or nothing when it
// is zero.
func AppendSfixed64[T ~int64](b []byte, num uint32, v T) []byte {
	if v == 0 {
		return b
	}

	return putFixed64(b, num, uint64(v))
}

// PutSfixed64 writes an sfixed64 field.
func PutSfixed64[T ~int64](b []byte, num uint32, v T) []byte {
	return putFixed64(b, num, uint64(v))
}

// PackSfixed64 writes one element of a packed sfixed64 field.
func PackSfixed64[T ~int64](b []byte, v T) []byte {
	return protowire.AppendFixed64(b, uint64(v))
}

// AppendString writes a string field, or nothing when it is empty.
func AppendString[T ~string](b []byte, num uint32, v T) []byte {
	if v == "" {
		return b
	}

	return PutString(b, num, v)
}

// PutString writes a string field.
func PutString[T ~string](b []byte, num uint32, v T) []byte {
	b = appendTag(b, num, protowire.BytesType)
	b = protowire.AppendVarint(b, uint64(len(v)))

	return append(b, v...)
}

// AppendBytes writes a bytes field holding a []byte, or nothing when it is empty.
func AppendBytes[T ~[]byte](b []byte, num uint32, v T) []byte {
	if len(v) == 0 {
		return b
	}

	return putRawBytes(b, num, v)
}

// PutBytes writes a bytes field holding a []byte.
func PutBytes[T ~[]byte](b []byte, num uint32, v T) []byte {
	return putRawBytes(b, num, v)
}

// SortedKeys returns the keys of m in ascending order: integers by value, strings by their bytes.
// A map field is written one entry per key in this order, so that equal maps encode to equal
// bytes; generated encoders call it.
func SortedKeys[M ~map[K]V, K cmp.Ordered, V any](m M) []K {
	return slices.Sorted(maps.Keys(m))
}

// AppendByteArray writes a bytes field holding a byte array, or nothing when every byte is zero.
// Pass the array as a slice: v.Hash[:].
func AppendByteArray(b []byte, num uint32, v []byte) []byte {
	if allZero(v) {
		return b
	}

	return putRawBytes(b, num, v)
}

// PutByteArray writes a bytes field holding a byte array. An array whose bytes are all zero is
// written as an empty value, which is how a zero element keeps its place.
func PutByteArray(b []byte, num uint32, v []byte) []byte {
	if allZero(v) {
		v = nil
	}

	return putRawBytes(b, num, v)
}

func putRawBytes(b []byte, num uint32, v []byte) []byte {
	b = appendTag(b, num, protowire.BytesType)
	b = protowire.AppendVarint(b, uint64(len(v)))

	return append(b, v...)
}

func allZero(b []byte) bool {
	for _, c := range b {
		if c != 0 {
			return false
		}
	}

	return true
}

// BeginMessage starts a length-delimited field: a nested message, a packed field, a map entry or
// the wrapper around a nested collection. It returns the buffer and the position its body starts
// at, which the matching End call takes.
func BeginMessage(b []byte, num uint32) ([]byte, int) {
	// One byte is held for the length, which is enough for bodies under 128 bytes.
	b = append(appendTag(b, num, protowire.BytesType), 0)

	return b, len(b)
}

// EndMessage finishes the field BeginMessage started at start, however long its body is. An empty
// body is kept: an element of a repeated field keeps its place.
func EndMessage(b []byte, start int) []byte {
	n := len(b) - start
	if n < 1<<7 {
		b[start-1] = byte(n) //nolint:gosec // G115: n is under 128 on this branch
		return b
	}

	// The length needs more than the one byte held for it: move the body up to make room.
	extra := protowire.SizeVarint(uint64(n)) - 1
	b = append(b, make([]byte, extra)...)
	copy(b[start+extra:], b[start:start+n])
	protowire.AppendVarint(b[:start-1], uint64(n))

	return b
}

// EndField finishes the field number num that BeginMessage started at start, and removes it
// altogether when its body is empty: a nested message whose fields are all zero is not written.
func EndField(b []byte, num uint32, start int) []byte {
	if len(b) == start {
		return b[:start-1-tagSize(num)]
	}

	return EndMessage(b, start)
}

// EndPackedArray finishes the packed field number num, holding an array, that BeginMessage started
// at start. It removes the field when every element is zero, which for every packed encoding is
// when every byte of the body is zero.
func EndPackedArray(b []byte, num uint32, start int) []byte {
	if allZero(b[start:]) {
		return b[:start-1-tagSize(num)]
	}

	return EndMessage(b, start)
}

// EndArray finishes an array of n elements of field number num, each written as its own
// length-delimited field, the first starting at first. It removes them all when every element is
// zero, which is when every one of them has an empty body.
func EndArray(b []byte, num uint32, first, n int) []byte {
	if len(b)-first == n*(tagSize(num)+1) {
		return b[:first]
	}

	return b
}
