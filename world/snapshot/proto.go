package snapshot

import (
	"google.golang.org/protobuf/encoding/protowire"
)

// The helpers below write protobuf wire format straight into a byte slice.

// appendVarintField appends a varint field, leaving it out when v is zero as proto3 does.
func appendVarintField(b []byte, num protowire.Number, v uint64) []byte {
	if v == 0 {
		return b
	}

	b = protowire.AppendTag(b, num, protowire.VarintType)

	return protowire.AppendVarint(b, v)
}

// appendBytesField appends a length-delimited field, leaving it out when v is empty.
func appendBytesField(b []byte, num protowire.Number, v []byte) []byte {
	if len(v) == 0 {
		return b
	}

	b = protowire.AppendTag(b, num, protowire.BytesType)

	return protowire.AppendBytes(b, v)
}

// appendStringField appends a string field, leaving it out when v is empty.
func appendStringField(b []byte, num protowire.Number, v string) []byte {
	if v == "" {
		return b
	}

	b = protowire.AppendTag(b, num, protowire.BytesType)

	return protowire.AppendString(b, v)
}

// appendRepeatedString appends one element of a repeated string field: written even when empty.
func appendRepeatedString(b []byte, num protowire.Number, v string) []byte {
	b = protowire.AppendTag(b, num, protowire.BytesType)

	return protowire.AppendString(b, v)
}

// beginLen starts a length-delimited field whose length is not known yet. It reserves one byte
// for the length; endLen writes it, moving the contents along when the length needs more.
func beginLen(b []byte, num protowire.Number) ([]byte, int) {
	b = protowire.AppendTag(b, num, protowire.BytesType)
	b = append(b, 0)

	return b, len(b)
}

// endLen finishes the field beginLen started at start.
func endLen(b []byte, start int) []byte {
	n := len(b) - start

	const oneByte = 0x80
	if n < oneByte {
		b[start-1] = byte(n) //nolint:gosec // n < 0x80
		return b
	}

	extra := protowire.SizeVarint(uint64(n)) - 1
	b = append(b, make([]byte, extra)...)
	copy(b[start+extra:], b[start:start+n])
	protowire.AppendVarint(b[:start-1], uint64(n))

	return b
}
