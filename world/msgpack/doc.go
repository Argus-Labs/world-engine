// Package msgpack implements World Engine Slim v4's wire codec and schema model.
//
// Values encode as standard RFC MessagePack with structs written as positional arrays in exported
// field order. Coders are compiled once at boot from [reflect.Type] into flat field-offset plans so
// hot-path encoding needs no generated Go files and allocates nothing for flat structs and slices.
//
// Decoding is hardened for untrusted network input: declared collection and byte lengths are
// checked against remaining bytes before allocating, recursion is capped at [MaxDepth], extra
// trailing struct elements are skipped, missing trailing elements are zero-filled, and decoded
// maps are always non-nil.
package msgpack

import "errors"

const (
	// ProtocolVersion is the World Engine Slim v4 wire protocol version.
	ProtocolVersion uint32 = 4

	// MaxDepth caps nested container recursion during decoding and skipping.
	MaxDepth = 64

	// MaxAcceptedHashes caps the rolling window of compatible ancestor schema hashes in schema.json.
	MaxAcceptedHashes = 16
)

var (
	// ErrTruncated reports an input shorter than the declared MessagePack item.
	ErrTruncated = errors.New("msgpack: truncated input")
	// ErrBadType reports a MessagePack tag that does not match the expected Go type.
	ErrBadType = errors.New("msgpack: unexpected wire type")
	// ErrMaxDepth reports nesting deeper than MaxDepth.
	ErrMaxDepth = errors.New("msgpack: max nesting depth exceeded")
	// ErrLengthBound reports a declared array, map, string, or bin length exceeding remaining bytes.
	ErrLengthBound = errors.New("msgpack: declared length exceeds remaining bytes")
	// ErrOverflow reports an integer value outside the target Go integer type's range.
	ErrOverflow = errors.New("msgpack: integer overflow")
	// ErrUnsupportedType reports a Go type that cannot be encoded on the wire.
	ErrUnsupportedType = errors.New("msgpack: unsupported Go type")
	// ErrBreakingSchema reports a schema change that breaks append-only wire compatibility.
	ErrBreakingSchema = errors.New("msgpack: breaking schema change")
	// ErrDuplicateName reports two types or nested structs claiming the same wire name.
	ErrDuplicateName = errors.New("msgpack: duplicate name")
	// ErrTypeIDCollision reports two distinct wire names hashing to the same uint32 TypeID.
	ErrTypeIDCollision = errors.New("msgpack: type ID collision")
)
