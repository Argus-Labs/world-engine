package msgpack

import (
	"encoding/binary"
	"math"
)

const (
	canonicalNaN32 uint32 = 0x7fc00000
	canonicalNaN64 uint64 = 0x7ff8000000000000
)

// Float32Bits returns v's IEEE-754 bits, normalizing every NaN to one canonical quiet NaN.
func Float32Bits(v float32) uint32 {
	if math.IsNaN(float64(v)) {
		return canonicalNaN32
	}

	return math.Float32bits(v)
}

// Float64Bits returns v's IEEE-754 bits, normalizing every NaN to one canonical quiet NaN.
func Float64Bits(v float64) uint64 {
	if math.IsNaN(v) {
		return canonicalNaN64
	}

	return math.Float64bits(v)
}

// AppendNil appends a MessagePack nil marker (0xc0).
func AppendNil(b []byte) []byte {
	return append(b, 0xc0)
}

// AppendBool appends a MessagePack boolean (0xc2 false, 0xc3 true).
func AppendBool(b []byte, v bool) []byte {
	if v {
		return append(b, 0xc3)
	}

	return append(b, 0xc2)
}

// AppendUint appends v in its shortest MessagePack unsigned integer encoding.
func AppendUint(b []byte, v uint64) []byte {
	switch {
	case v <= 0x7f:
		return append(b, byte(v))
	case v <= math.MaxUint8:
		return append(b, 0xcc, byte(v))
	case v <= math.MaxUint16:
		return binary.BigEndian.AppendUint16(append(b, 0xcd), uint16(v))
	case v <= math.MaxUint32:
		return binary.BigEndian.AppendUint32(append(b, 0xce), uint32(v))
	default:
		return binary.BigEndian.AppendUint64(append(b, 0xcf), v)
	}
}

// AppendInt appends v in its shortest MessagePack integer encoding.
func AppendInt(b []byte, v int64) []byte {
	if v >= 0 {
		return AppendUint(b, uint64(v))
	}

	switch {
	case v >= -32:
		return append(b, byte(int8(v))) //nolint:gosec // G115: v is in [-32, -1]
	case v >= math.MinInt8:
		return append(b, 0xd0, byte(int8(v))) //nolint:gosec // G115: v is in [-128, -33]
	case v >= math.MinInt16:
		return binary.BigEndian.AppendUint16(
			append(b, 0xd1),
			uint16(int16(v)), //nolint:gosec // G115: v fits in int16
		)
	case v >= math.MinInt32:
		return binary.BigEndian.AppendUint32(
			append(b, 0xd2),
			uint32(int32(v)), //nolint:gosec // G115: v fits in int32
		)
	default:
		return binary.BigEndian.AppendUint64(
			append(b, 0xd3),
			uint64(v), //nolint:gosec // G115: two's complement bit representation
		)
	}
}

// AppendFloat32 appends v as a MessagePack float32 (0xca) with canonical quiet NaN.
func AppendFloat32(b []byte, v float32) []byte {
	return binary.BigEndian.AppendUint32(append(b, 0xca), Float32Bits(v))
}

// AppendFloat64 appends v as a MessagePack float64 (0xcb) with canonical quiet NaN.
func AppendFloat64(b []byte, v float64) []byte {
	return binary.BigEndian.AppendUint64(append(b, 0xcb), Float64Bits(v))
}

// AppendString appends s as a MessagePack str.
func AppendString(b []byte, s string) []byte {
	n := len(s)
	switch {
	case n <= 31:
		b = append(b, byte(0xa0|n)) //nolint:gosec // G115: n <= 31
	case n <= math.MaxUint8:
		b = append(b, 0xd9, byte(n))
	case n <= math.MaxUint16:
		b = binary.BigEndian.AppendUint16(append(b, 0xda), uint16(n))
	default:
		b = binary.BigEndian.AppendUint32(
			append(b, 0xdb),
			uint32(n), //nolint:gosec // G115: wire string len fits in uint32
		)
	}

	return append(b, s...)
}

// AppendBytes appends p as a MessagePack bin. Nil and empty slices both write length 0.
func AppendBytes(b, p []byte) []byte {
	n := len(p)
	switch {
	case n <= math.MaxUint8:
		b = append(b, 0xc4, byte(n))
	case n <= math.MaxUint16:
		b = binary.BigEndian.AppendUint16(append(b, 0xc5), uint16(n))
	default:
		b = binary.BigEndian.AppendUint32(
			append(b, 0xc6),
			uint32(n), //nolint:gosec // G115: bounded frame length
		)
	}

	return append(b, p...)
}

// AppendArrayHeader appends a MessagePack array header of length n.
func AppendArrayHeader(b []byte, n int) []byte {
	switch {
	case n <= 15:
		return append(b, byte(0x90|n)) //nolint:gosec // G115: n <= 15
	case n <= math.MaxUint16:
		return binary.BigEndian.AppendUint16(append(b, 0xdc), uint16(n))
	default:
		return binary.BigEndian.AppendUint32(
			append(b, 0xdd),
			uint32(n), //nolint:gosec // G115: bounded collection length
		)
	}
}

// AppendMapHeader appends a MessagePack map header of length n.
func AppendMapHeader(b []byte, n int) []byte {
	switch {
	case n <= 15:
		return append(b, byte(0x80|n)) //nolint:gosec // G115: n <= 15
	case n <= math.MaxUint16:
		return binary.BigEndian.AppendUint16(append(b, 0xde), uint16(n))
	default:
		return binary.BigEndian.AppendUint32(
			append(b, 0xdf),
			uint32(n), //nolint:gosec // G115: bounded collection length
		)
	}
}
