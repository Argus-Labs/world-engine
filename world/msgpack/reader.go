package msgpack

import (
	"encoding/binary"
	"math"
)

// Reader reads MessagePack values from a byte slice with pre-allocation bounds checks and a
// nesting depth cap of [MaxDepth].
type Reader struct {
	b     []byte
	pos   int
	depth int
}

// NewReader returns a Reader over b.
func NewReader(b []byte) Reader {
	return Reader{b: b}
}

// Rem returns the number of unread bytes remaining.
func (r *Reader) Rem() int {
	return len(r.b) - r.pos
}

// Pos returns the current byte offset into the input slice.
func (r *Reader) Pos() int {
	return r.pos
}

// IsNil reports whether the next byte is a MessagePack nil marker without consuming it.
func (r *Reader) IsNil() bool {
	return r.pos < len(r.b) && r.b[r.pos] == 0xc0
}

// ReadNil consumes a MessagePack nil marker (0xc0).
func (r *Reader) ReadNil() error {
	tag, err := r.readByte()
	if err != nil {
		return err
	}

	if tag != 0xc0 {
		return ErrBadType
	}

	return nil
}

// ReadBool reads a MessagePack boolean.
func (r *Reader) ReadBool() (bool, error) {
	tag, err := r.readByte()
	if err != nil {
		return false, err
	}

	switch tag {
	case 0xc2:
		return false, nil
	case 0xc3:
		return true, nil
	default:
		return false, ErrBadType
	}
}

// ReadUint reads a non-negative MessagePack integer as uint64.
func (r *Reader) ReadUint() (uint64, error) {
	tag, err := r.readByte()
	if err != nil {
		return 0, err
	}

	switch {
	case tag <= 0x7f:
		return uint64(tag), nil
	case tag == 0xcc:
		v, err := r.readByte()
		return uint64(v), err
	case tag == 0xcd:
		v, err := r.readU16()
		return uint64(v), err
	case tag == 0xce:
		v, err := r.readU32()
		return uint64(v), err
	case tag == 0xcf:
		return r.readU64()
	default:
		return 0, ErrBadType
	}
}

// ReadInt reads a MessagePack signed or non-negative integer as int64.
func (r *Reader) ReadInt() (int64, error) {
	tag, err := r.readByte()
	if err != nil {
		return 0, err
	}

	if tag <= 0x7f {
		return int64(tag), nil
	}

	if tag >= 0xe0 {
		return int64(int8(tag)), nil //nolint:gosec // G115: negative fixint two's complement
	}

	return r.readTaggedInt(tag)
}

// ReadFloat32 reads a MessagePack float32 (0xca).
func (r *Reader) ReadFloat32() (float32, error) {
	tag, err := r.readByte()
	if err != nil {
		return 0, err
	}

	if tag != 0xca {
		return 0, ErrBadType
	}

	bits, err := r.readU32()
	if err != nil {
		return 0, err
	}

	return math.Float32frombits(bits), nil
}

// ReadFloat64 reads a MessagePack float64 (0xcb) or widens a float32 (0xca).
func (r *Reader) ReadFloat64() (float64, error) {
	tag, err := r.readByte()
	if err != nil {
		return 0, err
	}

	switch tag {
	case 0xcb:
		bits, err := r.readU64()
		if err != nil {
			return 0, err
		}

		return math.Float64frombits(bits), nil
	case 0xca:
		bits, err := r.readU32()
		if err != nil {
			return 0, err
		}

		return float64(math.Float32frombits(bits)), nil
	default:
		return 0, ErrBadType
	}
}

// ReadString reads a MessagePack string, copying its bytes out of the input buffer.
func (r *Reader) ReadString() (string, error) {
	n, err := r.readStrLen()
	if err != nil {
		return "", err
	}

	s := string(r.b[r.pos : r.pos+n])
	r.pos += n

	return s, nil
}

// ReadBytes reads a MessagePack bin payload into a newly allocated byte slice.
func (r *Reader) ReadBytes() ([]byte, error) {
	raw, err := r.ReadBytesView()
	if err != nil {
		return nil, err
	}

	out := make([]byte, len(raw))
	copy(out, raw)

	return out, nil
}

// ReadBytesView returns a zero-copy slice aliasing the reader's buffer for a MessagePack bin payload.
func (r *Reader) ReadBytesView() ([]byte, error) {
	n, err := r.readBinLen()
	if err != nil {
		return nil, err
	}

	out := r.b[r.pos : r.pos+n]
	r.pos += n

	return out, nil
}

// ReadArrayLen reads a MessagePack array length and verifies it cannot exceed remaining bytes.
func (r *Reader) ReadArrayLen() (int, error) {
	tag, err := r.readByte()
	if err != nil {
		return 0, err
	}

	var n uint32

	switch {
	case tag >= 0x90 && tag <= 0x9f:
		n = uint32(tag & 0x0f)
	case tag == 0xdc:
		v, err := r.readU16()
		if err != nil {
			return 0, err
		}

		n = uint32(v)
	case tag == 0xdd:
		v, err := r.readU32()
		if err != nil {
			return 0, err
		}

		n = v
	default:
		return 0, ErrBadType
	}

	if int64(n) > int64(r.Rem()) {
		return 0, ErrLengthBound
	}

	return int(n), nil
}

// ReadMapLen reads a MessagePack map length and verifies 2*n cannot exceed remaining bytes.
func (r *Reader) ReadMapLen() (int, error) {
	tag, err := r.readByte()
	if err != nil {
		return 0, err
	}

	var n uint32

	switch {
	case tag >= 0x80 && tag <= 0x8f:
		n = uint32(tag & 0x0f)
	case tag == 0xde:
		v, err := r.readU16()
		if err != nil {
			return 0, err
		}

		n = uint32(v)
	case tag == 0xdf:
		v, err := r.readU32()
		if err != nil {
			return 0, err
		}

		n = v
	default:
		return 0, ErrBadType
	}

	if int64(n)*2 > int64(r.Rem()) {
		return 0, ErrLengthBound
	}

	return int(n), nil
}

// Skip advances past one complete MessagePack value, enforcing bounds and [MaxDepth].
func (r *Reader) Skip() error {
	if r.depth >= MaxDepth {
		return ErrMaxDepth
	}

	r.depth++
	defer func() { r.depth-- }()

	tag, err := r.readByte()
	if err != nil {
		return err
	}

	if tag <= 0x7f || tag >= 0xe0 || tag == 0xc0 || tag == 0xc2 || tag == 0xc3 {
		return nil
	}

	if tag >= 0xa0 && tag <= 0xbf {
		return r.skipBytes(int(tag & 0x1f))
	}

	if tag >= 0x90 && tag <= 0x9f {
		return r.skipItems(int(tag & 0x0f))
	}

	if tag >= 0x80 && tag <= 0x8f {
		return r.skipItems(int(tag&0x0f) * 2)
	}

	return r.skipTagged(tag)
}

func (r *Reader) readByte() (byte, error) {
	if r.pos >= len(r.b) {
		return 0, ErrTruncated
	}

	v := r.b[r.pos]
	r.pos++

	return v, nil
}

func (r *Reader) readU16() (uint16, error) {
	if r.Rem() < 2 {
		return 0, ErrTruncated
	}

	v := binary.BigEndian.Uint16(r.b[r.pos:])
	r.pos += 2

	return v, nil
}

func (r *Reader) readU32() (uint32, error) {
	if r.Rem() < 4 {
		return 0, ErrTruncated
	}

	v := binary.BigEndian.Uint32(r.b[r.pos:])
	r.pos += 4

	return v, nil
}

func (r *Reader) readU64() (uint64, error) {
	if r.Rem() < 8 {
		return 0, ErrTruncated
	}

	v := binary.BigEndian.Uint64(r.b[r.pos:])
	r.pos += 8

	return v, nil
}

func (r *Reader) readTaggedInt(tag byte) (int64, error) {
	switch tag {
	case 0xcc:
		v, err := r.readByte()
		return int64(v), err
	case 0xcd:
		v, err := r.readU16()
		return int64(v), err
	case 0xce:
		v, err := r.readU32()
		return int64(v), err
	case 0xcf:
		v, err := r.readU64()
		if err != nil {
			return 0, err
		}

		if v > math.MaxInt64 {
			return 0, ErrOverflow
		}

		return int64(v), nil
	case 0xd0:
		v, err := r.readByte()
		return int64(int8(v)), err //nolint:gosec // G115: int8 two's complement bit cast
	case 0xd1:
		v, err := r.readU16()
		return int64(int16(v)), err //nolint:gosec // G115: two's complement bit cast
	case 0xd2:
		v, err := r.readU32()
		return int64(int32(v)), err //nolint:gosec // G115: two's complement bit cast
	case 0xd3:
		v, err := r.readU64()
		return int64(v), err //nolint:gosec // G115: two's complement bit cast
	default:
		return 0, ErrBadType
	}
}

func (r *Reader) readStrLen() (int, error) {
	tag, err := r.readByte()
	if err != nil {
		return 0, err
	}

	var n uint32

	switch {
	case tag >= 0xa0 && tag <= 0xbf:
		n = uint32(tag & 0x1f)
	case tag == 0xd9:
		v, err := r.readByte()
		if err != nil {
			return 0, err
		}

		n = uint32(v)
	case tag == 0xda:
		v, err := r.readU16()
		if err != nil {
			return 0, err
		}

		n = uint32(v)
	case tag == 0xdb:
		v, err := r.readU32()
		if err != nil {
			return 0, err
		}

		n = v
	default:
		return 0, ErrBadType
	}

	if int64(n) > int64(r.Rem()) {
		return 0, ErrLengthBound
	}

	return int(n), nil
}

func (r *Reader) readBinLen() (int, error) {
	tag, err := r.readByte()
	if err != nil {
		return 0, err
	}

	var n uint32

	switch tag {
	case 0xc4:
		v, err := r.readByte()
		if err != nil {
			return 0, err
		}

		n = uint32(v)
	case 0xc5:
		v, err := r.readU16()
		if err != nil {
			return 0, err
		}

		n = uint32(v)
	case 0xc6:
		v, err := r.readU32()
		if err != nil {
			return 0, err
		}

		n = v
	default:
		return 0, ErrBadType
	}

	if int64(n) > int64(r.Rem()) {
		return 0, ErrLengthBound
	}

	return int(n), nil
}

func (r *Reader) skipBytes(n int) error {
	if n < 0 || n > r.Rem() {
		return ErrLengthBound
	}

	r.pos += n

	return nil
}

func (r *Reader) skipItems(n int) error {
	if n < 0 || n > r.Rem() {
		return ErrLengthBound
	}

	for range n {
		if err := r.Skip(); err != nil {
			return err
		}
	}

	return nil
}

func (r *Reader) skipTagged(tag byte) error {
	switch tag {
	case 0xcc, 0xd0:
		return r.skipBytes(1)
	case 0xcd, 0xd1, 0xd4:
		return r.skipBytes(2)
	case 0xd5:
		return r.skipBytes(3)
	case 0xca, 0xce, 0xd2:
		return r.skipBytes(4)
	case 0xd6:
		return r.skipBytes(5)
	case 0xcb, 0xcf, 0xd3:
		return r.skipBytes(8)
	case 0xd7:
		return r.skipBytes(9)
	case 0xd8:
		return r.skipBytes(17)
	default:
		return r.skipVarTagged(tag)
	}
}

func (r *Reader) skipVarTagged(tag byte) error {
	switch tag {
	case 0xc4, 0xd9, 0xc5, 0xda, 0xc6, 0xdb:
		return r.skipVarBytes(tag, 0)
	case 0xc7, 0xc8, 0xc9:
		return r.skipVarBytes(tag, 1)
	case 0xdc, 0xdd, 0xde, 0xdf:
		return r.skipVarContainer(tag)
	default:
		return ErrBadType
	}
}

func (r *Reader) skipVarBytes(tag byte, extra int) error {
	n, err := r.readLenByWidth(tag)
	if err != nil {
		return err
	}

	if int64(n)+int64(extra) > int64(r.Rem()) {
		return ErrLengthBound
	}

	return r.skipBytes(int(n) + extra)
}

func (r *Reader) skipVarContainer(tag byte) error {
	n, err := r.readLenByWidth(tag)
	if err != nil {
		return err
	}

	mult := int64(1)
	if tag == 0xde || tag == 0xdf {
		mult = 2
	}

	if int64(n)*mult > int64(r.Rem()) {
		return ErrLengthBound
	}

	return r.skipItems(int(int64(n) * mult))
}

func (r *Reader) readLenByWidth(tag byte) (uint32, error) {
	switch tag {
	case 0xc4, 0xd9, 0xc7:
		v, err := r.readByte()
		return uint32(v), err
	case 0xc5, 0xda, 0xc8, 0xdc, 0xde:
		v, err := r.readU16()
		return uint32(v), err
	case 0xc6, 0xdb, 0xc9, 0xdd, 0xdf:
		return r.readU32()
	default:
		return 0, ErrBadType
	}
}
