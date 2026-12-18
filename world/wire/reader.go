package wire

import (
	"errors"
	"fmt"
	"math"
	"unicode/utf8"
	"unsafe"

	"google.golang.org/protobuf/encoding/protowire"
)

// ErrMalformed reports bytes that are not a valid encoding of the type being decoded.
var ErrMalformed = errors.New("wire: malformed payload")

// MaxDepth is how deeply messages may nest in a payload. A type can hold itself through a slice,
// so input, not the schema, decides how deep decoding goes; the limit keeps hostile input from
// exhausting the stack.
const MaxDepth = 1000

const (
	bitsPerByte = 8
	wordBits    = 64
)

// Reader walks the fields of one encoded message. Generated decoders drive it:
//
//	for r.Next() {
//		switch r.Num() {
//		case 1:
//			v.HP = wire.ReadSint[int](r)
//		case 2:
//			sub := r.Message()
//			decodePosition(&sub, &v.Pos)
//			r.Fail(sub.Err())
//		default:
//			r.Skip()
//		}
//	}
//
// A Reader remembers the first error. After one, Next reports false and every read returns zero,
// so a decoder checks Err once, at the end.
type Reader struct {
	b     []byte
	num   uint32
	typ   protowire.Type
	depth int
	// lax is set when the bytes were written by this package's own encoder, as a snapshot's are:
	// strings are then taken as they are.
	lax bool
	err error
}

// NewReader returns a reader over the encoded message b. It is strict: a string that is not valid
// UTF-8 is an error, as proto3 has it.
func NewReader(b []byte) Reader {
	return Reader{b: b, depth: MaxDepth}
}

// newLaxReader returns a reader that does not check strings. A snapshot must restore whatever
// the state held, including a string a system cut in the middle of a character.
func newLaxReader(b []byte) Reader {
	return Reader{b: b, depth: MaxDepth, lax: true}
}

// Next moves to the next field and reports whether there is one.
func (r *Reader) Next() bool {
	if r.err != nil || len(r.b) == 0 {
		return false
	}

	num, typ, n := protowire.ConsumeTag(r.b)
	if n < 0 || num > maxFieldNumber {
		r.fail("a field tag is invalid")
		return false
	}

	r.b = r.b[n:]
	r.num, r.typ = uint32(num), typ //nolint:gosec // G115: checked against maxFieldNumber above

	return true
}

// Num returns the number of the current field.
func (r *Reader) Num() uint32 {
	return r.num
}

// Err returns the first error the reader met. It wraps ErrMalformed.
func (r *Reader) Err() error {
	return r.err
}

// Fail records err as the reader's error, unless err is nil or the reader already has one.
func (r *Reader) Fail(err error) {
	if r.err == nil && err != nil {
		r.err = err
	}
}

func (r *Reader) fail(what string) {
	if r.err == nil {
		r.err = fmt.Errorf("%w: %s", ErrMalformed, what)
	}
}

func (r *Reader) failField(what string) {
	if r.err == nil {
		r.err = fmt.Errorf("%w: field %d %s", ErrMalformed, r.num, what)
	}
}

// Skip passes over the current field, which the decoder does not know.
func (r *Reader) Skip() {
	if r.err != nil {
		return
	}

	//nolint:gosec // G115: a field number is at most 29 bits
	n := protowire.ConsumeFieldValue(protowire.Number(r.num), r.typ, r.b)
	if n < 0 {
		r.failField("is truncated or invalid")
		return
	}

	r.b = r.b[n:]
}

func (r *Reader) varint() uint64 {
	if r.err != nil {
		return 0
	}

	if r.typ != protowire.VarintType {
		r.failField("has the wrong wire type")
		return 0
	}

	return r.rawVarint()
}

// rawVarint reads a varint with no regard to the current field's wire type.
func (r *Reader) rawVarint() uint64 {
	v, n := protowire.ConsumeVarint(r.b)
	if n < 0 {
		r.failField("holds an invalid varint")
		return 0
	}

	r.b = r.b[n:]

	return v
}

func (r *Reader) fixed32() uint32 {
	if r.err != nil {
		return 0
	}

	if r.typ != protowire.Fixed32Type {
		r.failField("has the wrong wire type")
		return 0
	}

	return r.rawFixed32()
}

func (r *Reader) rawFixed32() uint32 {
	v, n := protowire.ConsumeFixed32(r.b)
	if n < 0 {
		r.failField("is truncated")
		return 0
	}

	r.b = r.b[n:]

	return v
}

func (r *Reader) fixed64() uint64 {
	if r.err != nil {
		return 0
	}

	if r.typ != protowire.Fixed64Type {
		r.failField("has the wrong wire type")
		return 0
	}

	return r.rawFixed64()
}

func (r *Reader) rawFixed64() uint64 {
	v, n := protowire.ConsumeFixed64(r.b)
	if n < 0 {
		r.failField("is truncated")
		return 0
	}

	r.b = r.b[n:]

	return v
}

// Bytes returns the body of the current length-delimited field. It aliases the input.
func (r *Reader) Bytes() []byte {
	if r.err != nil {
		return nil
	}

	if r.typ != protowire.BytesType {
		r.failField("has the wrong wire type")
		return nil
	}

	v, n := protowire.ConsumeBytes(r.b)
	if n < 0 {
		r.failField("is truncated")
		return nil
	}

	r.b = r.b[n:]

	return v
}

// Message returns a reader over the current field, which holds a nested message: a struct, a map
// entry, or the wrapper of a nested collection. When the nested decoder is done, pass the
// returned reader's Err to Fail. A message nested deeper than MaxDepth is an error.
func (r *Reader) Message() Reader {
	sub := Reader{depth: r.depth - 1, lax: r.lax}

	if r.err == nil && sub.depth <= 0 {
		r.fail(fmt.Sprintf("messages nest deeper than %d levels", MaxDepth))
	}

	sub.b = r.Bytes()
	sub.err = r.err

	return sub
}

// packed returns a reader over the elements of the current field when it is packed, and reports
// false when the field holds a single element in its own wire type.
func (r *Reader) packed() (Reader, bool) {
	if r.err != nil || r.typ != protowire.BytesType {
		return Reader{}, false
	}

	return Reader{b: r.Bytes(), num: r.num, depth: r.depth, lax: r.lax}, true
}

// more reports whether a packed reader has another element.
func (r *Reader) more() bool {
	return r.err == nil && len(r.b) > 0
}

// ArrayDone checks, once a message is read, that an array field received either no elements or
// exactly as many as the array holds.
func (r *Reader) ArrayDone(got, want int) {
	if got != 0 && got != want {
		r.fail(fmt.Sprintf("an array of %d elements was sent %d", want, got))
	}
}

// ReadBool reads a bool field. Any value other than zero is true.
func ReadBool[T ~bool](r *Reader) T {
	return r.varint() != 0
}

// ReadSint reads a signed integer field, and fails when the value does not fit T.
func ReadSint[T Signed](r *Reader) T {
	return sintOf[T](r, r.varint())
}

func sintOf[T Signed](r *Reader, raw uint64) T {
	v := protowire.DecodeZigZag(raw)

	if size := unsafe.Sizeof(T(0)) * bitsPerByte; size < wordBits {
		if limit := int64(1) << (size - 1); v < -limit || v >= limit {
			r.failField("does not fit its integer type")
			return 0
		}
	}

	return T(v)
}

// ReadUint reads an unsigned integer field, and fails when the value does not fit T.
func ReadUint[T Unsigned](r *Reader) T {
	return uintOf[T](r, r.varint())
}

func uintOf[T Unsigned](r *Reader, v uint64) T {
	if size := unsafe.Sizeof(T(0)) * bitsPerByte; size < wordBits && v>>size != 0 {
		r.failField("does not fit its integer type")
		return 0
	}

	return T(v)
}

// float32From returns the float with the given bits, or the canonical NaN for any NaN.
func float32From(bits uint32) float32 {
	return math.Float32frombits(Float32Bits(math.Float32frombits(bits)))
}

func float64From(bits uint64) float64 {
	return math.Float64frombits(Float64Bits(math.Float64frombits(bits)))
}

// ReadFloat32 reads a float field. Every NaN is read as the canonical one.
func ReadFloat32[T ~float32](r *Reader) T {
	return T(float32From(r.fixed32()))
}

// ReadFloat64 reads a double field. Every NaN is read as the canonical one.
func ReadFloat64[T ~float64](r *Reader) T {
	return T(float64From(r.fixed64()))
}

// ReadFixed64 reads a fixed64 field, which is how an Entity travels.
func ReadFixed64[T ~uint64](r *Reader) T {
	return T(r.fixed64())
}

// ReadSfixed64 reads an sfixed64 field, which is how a fixed.Fixed travels.
func ReadSfixed64[T ~int64](r *Reader) T {
	return T(r.fixed64())
}

// ReadString reads a string field. The string is a copy of the input. A string that is not valid
// UTF-8 is an error, except in a snapshot.
func ReadString[T ~string](r *Reader) T {
	b := r.Bytes()
	if !r.lax && !utf8.Valid(b) {
		r.failField("is a string that is not valid UTF-8")
		return ""
	}

	return T(b)
}

// ReadBools appends the elements of a repeated bool field to dst, packed or not.
func ReadBools[T ~bool](r *Reader, dst []T) []T {
	p, ok := r.packed()
	if !ok {
		return append(dst, ReadBool[T](r))
	}

	for p.more() {
		dst = append(dst, p.rawVarint() != 0)
	}

	r.Fail(p.err)

	return dst
}

// ReadSints appends the elements of a repeated signed integer field to dst, packed or not.
func ReadSints[T Signed](r *Reader, dst []T) []T {
	p, ok := r.packed()
	if !ok {
		return append(dst, ReadSint[T](r))
	}

	for p.more() {
		dst = append(dst, sintOf[T](&p, p.rawVarint()))
	}

	r.Fail(p.err)

	return dst
}

// ReadUints appends the elements of a repeated unsigned integer field to dst, packed or not.
func ReadUints[T Unsigned](r *Reader, dst []T) []T {
	p, ok := r.packed()
	if !ok {
		return append(dst, ReadUint[T](r))
	}

	for p.more() {
		dst = append(dst, uintOf[T](&p, p.rawVarint()))
	}

	r.Fail(p.err)

	return dst
}

// ReadFloat32s appends the elements of a repeated float field to dst, packed or not.
func ReadFloat32s[T ~float32](r *Reader, dst []T) []T {
	p, ok := r.packed()
	if !ok {
		return append(dst, ReadFloat32[T](r))
	}

	for p.more() {
		dst = append(dst, T(float32From(p.rawFixed32())))
	}

	r.Fail(p.err)

	return dst
}

// ReadFloat64s appends the elements of a repeated double field to dst, packed or not.
func ReadFloat64s[T ~float64](r *Reader, dst []T) []T {
	p, ok := r.packed()
	if !ok {
		return append(dst, ReadFloat64[T](r))
	}

	for p.more() {
		dst = append(dst, T(float64From(p.rawFixed64())))
	}

	r.Fail(p.err)

	return dst
}

// ReadFixed64s appends the elements of a repeated fixed64 field to dst, packed or not.
func ReadFixed64s[T ~uint64](r *Reader, dst []T) []T {
	p, ok := r.packed()
	if !ok {
		return append(dst, ReadFixed64[T](r))
	}

	for p.more() {
		dst = append(dst, T(p.rawFixed64()))
	}

	r.Fail(p.err)

	return dst
}

// ReadSfixed64s appends the elements of a repeated sfixed64 field to dst, packed or not.
func ReadSfixed64s[T ~int64](r *Reader, dst []T) []T {
	p, ok := r.packed()
	if !ok {
		return append(dst, ReadSfixed64[T](r))
	}

	for p.more() {
		dst = append(dst, T(p.rawFixed64()))
	}

	r.Fail(p.err)

	return dst
}

// ReadByteArray reads a bytes field into a byte array, passed as a slice: v.Hash[:]. The field
// must hold no bytes, which leaves the array zero, or exactly as many as the array.
func ReadByteArray(r *Reader, dst []byte) {
	src := r.Bytes()

	switch len(src) {
	case 0:
		clear(dst)
	case len(dst):
		copy(dst, src)
	default:
		r.failField(fmt.Sprintf("holds %d bytes for an array of %d", len(src), len(dst)))
	}
}

// The Read*Into functions read the elements the current field holds, packed or not, into an
// array, passed as a slice: v.Grid[:]. n is how many elements the array has received so far and
// the result is how many it has received now. Elements past the end of the array are read and
// dropped; ArrayDone reports them once the message is read.

// into stores v as element n of dst, when dst has room for it.
func into[T any](dst []T, n int, v T) int {
	if n < len(dst) {
		dst[n] = v
	}

	return n + 1
}

// ReadBoolsInto reads the elements of a repeated bool field into an array.
func ReadBoolsInto[T ~bool](r *Reader, dst []T, n int) int {
	p, ok := r.packed()
	if !ok {
		return into(dst, n, ReadBool[T](r))
	}

	for p.more() {
		n = into(dst, n, T(p.rawVarint() != 0))
	}

	r.Fail(p.err)

	return n
}

// ReadSintsInto reads the elements of a repeated signed integer field into an array.
func ReadSintsInto[T Signed](r *Reader, dst []T, n int) int {
	p, ok := r.packed()
	if !ok {
		return into(dst, n, ReadSint[T](r))
	}

	for p.more() {
		n = into(dst, n, sintOf[T](&p, p.rawVarint()))
	}

	r.Fail(p.err)

	return n
}

// ReadUintsInto reads the elements of a repeated unsigned integer field into an array.
func ReadUintsInto[T Unsigned](r *Reader, dst []T, n int) int {
	p, ok := r.packed()
	if !ok {
		return into(dst, n, ReadUint[T](r))
	}

	for p.more() {
		n = into(dst, n, uintOf[T](&p, p.rawVarint()))
	}

	r.Fail(p.err)

	return n
}

// ReadFloat32sInto reads the elements of a repeated float field into an array.
func ReadFloat32sInto[T ~float32](r *Reader, dst []T, n int) int {
	p, ok := r.packed()
	if !ok {
		return into(dst, n, ReadFloat32[T](r))
	}

	for p.more() {
		n = into(dst, n, T(float32From(p.rawFixed32())))
	}

	r.Fail(p.err)

	return n
}

// ReadFloat64sInto reads the elements of a repeated double field into an array.
func ReadFloat64sInto[T ~float64](r *Reader, dst []T, n int) int {
	p, ok := r.packed()
	if !ok {
		return into(dst, n, ReadFloat64[T](r))
	}

	for p.more() {
		n = into(dst, n, T(float64From(p.rawFixed64())))
	}

	r.Fail(p.err)

	return n
}

// ReadFixed64sInto reads the elements of a repeated fixed64 field into an array.
func ReadFixed64sInto[T ~uint64](r *Reader, dst []T, n int) int {
	p, ok := r.packed()
	if !ok {
		return into(dst, n, ReadFixed64[T](r))
	}

	for p.more() {
		n = into(dst, n, T(p.rawFixed64()))
	}

	r.Fail(p.err)

	return n
}

// ReadSfixed64sInto reads the elements of a repeated sfixed64 field into an array.
func ReadSfixed64sInto[T ~int64](r *Reader, dst []T, n int) int {
	p, ok := r.packed()
	if !ok {
		return into(dst, n, ReadSfixed64[T](r))
	}

	for p.more() {
		n = into(dst, n, T(p.rawFixed64()))
	}

	r.Fail(p.err)

	return n
}
