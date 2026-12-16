package wire_test

import (
	"bytes"
	"fmt"
	"math"
	"math/rand/v2"
	"reflect"
	"slices"
	"testing"
	"unsafe"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protowire"

	"github.com/argus-labs/world-engine/tests/testutil"
	"github.com/argus-labs/world-engine/world"
	"github.com/argus-labs/world-engine/world/wire"
)

// randomEntries returns n registered types of random shape, plus a few fixed ones that cover what
// [reflect.StructOf] cannot build: a registered struct that other types also hold, a registered
// scalar and a registered array.
func randomEntries(r *rand.Rand, n int) []world.SchemaEntry {
	kinds := []world.Kind{world.KindComponent, world.KindSingleton, world.KindCommand, world.KindEvent}

	entries := make([]world.SchemaEntry, 0, n+3)
	for i := range n {
		prefix := fmt.Sprintf("T%d", i)
		entries = append(entries, world.SchemaEntry{
			Name: "rand." + prefix, Kind: pick(r, kinds), Type: randomStruct(r, prefix, 2),
		})
	}

	return append(entries,
		world.SchemaEntry{Name: "rand.Leaf", Kind: world.KindComponent, Type: typeOf[Leaf]()},
		world.SchemaEntry{Name: "rand.Score", Kind: world.KindSingleton, Type: typeOf[Score]()},
		world.SchemaEntry{Name: "rand.Grid", Kind: world.KindEvent, Type: typeOf[Grid]()},
	)
}

// TestRoundTripRandomSchemas is the round-trip property over random schemas and random values, for
// the reflection codec. For every value it checks that:
//
//   - stock protobuf, given the .proto `world gen` would emit, reads the bytes and writes the
//     same bytes back (so the encoding is valid and canonical);
//   - decoding gives back an equal value, and encoding that gives the same bytes;
//   - a valid encoding laid out as differently as protobuf allows decodes to the same value;
//   - Equal holds for two values exactly when their encodings are the same.
func TestRoundTripRandomSchemas(t *testing.T) {
	t.Parallel()

	const (
		schemas = 60
		values  = 25
	)

	r := testutil.NewRand(t)
	fill := &filler{r: r}

	for s := range schemas {
		b := bind(t, "rand", randomEntries(r, 3))

		for _, entry := range b.catalog.Entries() {
			for v := range values {
				where := fmt.Sprintf("schema %d, %s, value %d", s, entry.Name, v)

				val := reflect.New(entry.Type)
				fill.fill(val.Elem())
				encoded := entry.Codec.Append(nil, val.UnsafePointer())

				msg := b.stockRoundTrip(t, entry.Name, encoded)

				decoded := reflect.New(entry.Type)
				require.NoError(t, entry.Codec.Decode(encoded, decoded.UnsafePointer()), where)
				require.True(t, entry.Codec.Equal(val.UnsafePointer(), decoded.UnsafePointer()),
					"%s: the decoded value is not equal to the one encoded (%d bytes)", where, len(encoded))
				sameBytesf(t, encoded, entry.Codec.Append(nil, decoded.UnsafePointer()), "%s: re-encoded", where)

				// Appending to a buffer that already holds bytes writes the same encoding after them.
				prefix := []byte("prefix")
				sameBytesf(t, append([]byte("prefix"), encoded...), entry.Codec.Append(prefix, val.UnsafePointer()),
					"%s: appended to a prefix", where)

				// Decode replaces the value: what was there before leaves no trace.
				dirty := reflect.New(entry.Type)
				fill.fill(dirty.Elem())

				alt := altMarshal(r, msg)
				require.NoError(t, entry.Codec.Decode(alt, dirty.UnsafePointer()), "%s: alt %x", where, alt)
				sameBytesf(t, encoded, entry.Codec.Append(nil, dirty.UnsafePointer()),
					"%s: a differently laid out encoding decoded to another value: %x", where, alt)

				// A second value, sometimes the same one: Equal holds exactly when the bytes agree.
				other := reflect.New(entry.Type)
				if r.IntN(3) == 0 {
					other.Elem().Set(val.Elem())
				} else {
					fill.fill(other.Elem())
				}

				same := bytes.Equal(encoded, entry.Codec.Append(nil, other.UnsafePointer()))
				require.Equal(t, same, entry.Codec.Equal(val.UnsafePointer(), other.UnsafePointer()), where)
			}
		}
	}
}

// TestRoundTripAnyNaN: a NaN of any sign and payload is written as the one canonical NaN, so the
// bytes survive a round trip even though the value's bits do not, and the value that comes back
// is equal to the one that went in.
func TestRoundTripAnyNaN(t *testing.T) {
	t.Parallel()

	r := testutil.NewRand(t)
	fill := &filler{r: r, rawNaN: true}

	for range 20 {
		b := bind(t, "rand", randomEntries(r, 3))

		for _, entry := range b.catalog.Entries() {
			for range 20 {
				val := reflect.New(entry.Type)
				fill.fill(val.Elem())
				encoded := entry.Codec.Append(nil, val.UnsafePointer())

				b.stockRoundTrip(t, entry.Name, encoded)

				decoded := reflect.New(entry.Type)
				require.NoError(t, entry.Codec.Decode(encoded, decoded.UnsafePointer()))
				sameBytesf(t, encoded, entry.Codec.Append(nil, decoded.UnsafePointer()), "re-encoded")

				// The decoded value holds canonical NaNs where the original held others: still equal.
				require.True(t, entry.Codec.Equal(val.UnsafePointer(), decoded.UnsafePointer()))
			}
		}
	}
}

type floats struct {
	F32 float32
	F64 float64
	L32 world.List[float32]
	A64 [2]float64
	M   world.Map[int, float64]
}

// TestCanonicalNaN pins down what "one canonical NaN" means, with NaNs computed at run time the
// way a system would produce them: amd64 and arm64 give those different bits.
func TestCanonicalNaN(t *testing.T) {
	t.Parallel()

	b := bind(t, "nan", []world.SchemaEntry{
		{Name: "nan.Floats", Kind: world.KindComponent, Type: typeOf[floats]()},
	})
	codec, err := wire.CodecFor[floats](b.catalog)
	require.NoError(t, err)

	zero32, zero64 := runtimeZero[float32](), runtimeZero[float64]()
	computed := floats{F32: zero32 / zero32, F64: zero64 / zero64, A64: [2]float64{zero64 / zero64, 1}}
	computed.L32.Append(zero32/zero32, -(zero32 / zero32))
	computed.M.Set(1, -(zero64 / zero64))

	canonical := floats{
		F32: math.Float32frombits(wire.CanonicalNaN32),
		F64: math.Float64frombits(wire.CanonicalNaN64),
		A64: [2]float64{math.Float64frombits(wire.CanonicalNaN64), 1},
	}
	canonical.L32.Append(math.Float32frombits(wire.CanonicalNaN32), math.Float32frombits(wire.CanonicalNaN32))
	canonical.M.Set(1, math.Float64frombits(wire.CanonicalNaN64))

	encoded := codec.Append(nil, &computed)
	assert.Equal(t, codec.Append(nil, &canonical), encoded, "a computed NaN is written as the canonical NaN")

	var decoded floats

	require.NoError(t, codec.Decode(encoded, &decoded))
	assert.True(t, codec.Equal(&canonical, &decoded), "a NaN is read as the canonical NaN")

	// A NaN with a payload, as a client might send it.
	payload := floats{F32: math.Float32frombits(0xffc12345), F64: math.Float64frombits(0xfff8000000abcdef)}
	assert.Equal(t,
		codec.Append(nil, &floats{F32: canonical.F32, F64: canonical.F64}),
		codec.Append(nil, &payload))
}

// runtimeZero returns zero in a way the compiler cannot fold, so that 0/0 is computed by the CPU.
func runtimeZero[T float32 | float64]() T {
	var sink [1]T

	return sink[len(sink)-1]
}

// TestStrings: a string from outside must be valid UTF-8, as proto3 requires; a string in a
// snapshot is restored whatever it holds.
func TestStrings(t *testing.T) {
	t.Parallel()

	type named struct {
		Name  string
		Names world.List[Label]
		ByKey world.Map[string, string]
	}

	b := bind(t, "str", []world.SchemaEntry{{Name: "str.Named", Kind: world.KindCommand, Type: typeOf[named]()}})
	codec, err := wire.CodecFor[named](b.catalog)
	require.NoError(t, err)

	const cut = "caf\xc3" // "café" cut in the middle of its last character

	for name, value := range map[string]named{
		"field":   {Name: cut},
		"element": {Names: world.ListOf(Label(cut))},
		"value":   {ByKey: mapOf("k", cut)},
		"key":     {ByKey: mapOf(cut, "v")},
	} {
		encoded := codec.Append(nil, &value)

		var decoded named

		err := codec.Decode(encoded, &decoded)
		require.ErrorIs(t, err, wire.ErrMalformed, name)
		require.ErrorContains(t, err, "UTF-8", name)

		require.NoError(t, codec.Row().DecodeStored(encoded, unsafe.Pointer(&decoded)), name)
		assert.True(t, codec.Equal(&value, &decoded), name)

		// A stored row must not relax the next live decode, and a failed
		// decode must not leave an error or a partial value in the next one.
		require.ErrorIs(t, codec.Decode(encoded, &decoded), wire.ErrMalformed, name)
		require.NoError(t, codec.Decode(nil, &decoded), name)
		assert.Equal(t, named{}, decoded, name)
	}
}

// TestDecodeRejects lists input the decoder must refuse with an error.
func TestDecodeRejects(t *testing.T) {
	t.Parallel()

	type target struct {
		Small int8
		Byte  uint8
		Arr   [3]int32
		Hash  [4]byte
		Inner Pair
		List  world.List[uint16]
		Map   world.Map[int8, string]
		Text  string
	}

	b := bind(
		t,
		"rej",
		[]world.SchemaEntry{{Name: "rej.Target", Kind: world.KindCommand, Type: typeOf[target]()}},
	)
	codec, err := wire.CodecFor[target](b.catalog)
	require.NoError(t, err)

	for name, input := range map[string][]byte{
		"truncated tag":                  {0x80},
		"field number zero":              {0x00, 0x00},
		"truncated varint":               {0x08, 0x80},
		"varint for a message field":     {0x28, 0x01},
		"fixed32 for a varint field":     {0x0d, 1, 0, 0, 0},
		"length past the end":            {0x42, 0x05, 'a'},
		"int8 out of range":              {0x08, 0x80, 0x02}, // zigzag 256 = 128
		"uint8 out of range":             {0x10, 0x80, 0x02},
		"array with too few elements":    {0x1a, 0x02, 0x02, 0x04},
		"array with too many elements":   {0x1a, 0x04, 0x02, 0x04, 0x06, 0x08},
		"byte array of the wrong length": {0x22, 0x02, 0xaa, 0xbb},
		"truncated nested message":       {0x2a, 0x02, 0x08},
		"list element out of range":      {0x32, 0x03, 0x80, 0x80, 0x04},
		"truncated packed element":       {0x32, 0x01, 0x80},
		"map key out of range":           {0x3a, 0x03, 0x08, 0x80, 0x02},
		"end group with no start":        {0x0c},
		"unknown field, truncated":       {0xca, 0x3e, 0x05, 'a'},
	} {
		var decoded target

		err := codec.Decode(input, &decoded)
		require.ErrorIs(t, err, wire.ErrMalformed, name)
	}

	// The limits themselves are accepted.
	var decoded target

	require.NoError(t, codec.Decode([]byte{0x08, 0xff, 0x01, 0x10, 0xff, 0x01}, &decoded))
	assert.Equal(t, target{Small: -128, Byte: 255}, decoded)
}

// TestDecodeDepthLimit: a type that holds itself can be nested as deep as the input says, so the
// decoder stops at MaxDepth with an error and does not run out of stack.
func TestDecodeDepthLimit(t *testing.T) {
	t.Parallel()

	b := bind(
		t,
		"deep",
		[]world.SchemaEntry{{Name: "deep.Leaf", Kind: world.KindComponent, Type: typeOf[Leaf]()}},
	)
	codec, err := wire.CodecFor[Leaf](b.catalog)
	require.NoError(t, err)

	kids, ok := b.lock.Types[0].Field("Kids")
	require.True(t, ok)

	nest := func(levels int) []byte {
		// Each level contains a single Kids field. Size the bodies inside out,
		// then write the headers outside in to avoid copying every inner message.
		tag := protowire.AppendTag(nil, protowire.Number(kids.Number), protowire.BytesType)
		bodySizes := make([]int, levels)
		size := 0

		for i := range bodySizes {
			bodySizes[i] = size
			size = len(tag) + protowire.SizeBytes(size)
		}

		encoded := make([]byte, 0, size)

		for _, n := range slices.Backward(bodySizes) {
			encoded = append(encoded, tag...)
			encoded = protowire.AppendVarint(encoded, uint64(n))
		}

		return encoded
	}

	var decoded Leaf

	require.NoError(t, codec.Decode(nest(wire.MaxDepth-1), &decoded))
	require.ErrorIs(t, codec.Decode(nest(wire.MaxDepth+1), &decoded), wire.ErrMalformed)
	require.ErrorIs(t, codec.Decode(nest(200_000), &decoded), wire.ErrMalformed)
}

func mapOf[K interface{ ~string }, V any](k K, v V) world.Map[K, V] {
	var m world.Map[K, V]

	m.Set(k, v)

	return m
}

func TestReflectionArrayOverflowAndListEquality(t *testing.T) {
	t.Parallel()

	type row struct {
		Arr    [2]string
		Packed [2]int32
		Tags   world.List[string]
		Nums   world.List[int32]
	}

	b := bind(t, "ref", []world.SchemaEntry{{Name: "ref.Row", Kind: world.KindComponent, Type: typeOf[row]()}})
	codec, err := wire.CodecFor[row](b.catalog)
	require.NoError(t, err)

	a := row{
		Arr:    [2]string{"a", "b"},
		Packed: [2]int32{10, 20},
		Tags:   world.ListOf("alpha", "beta", "gamma"),
		Nums:   world.ListOf[int32](1, 2, 3),
	}
	same := row{
		Arr:    [2]string{"a", "b"},
		Packed: [2]int32{10, 20},
		Tags:   world.ListOf("alpha", "beta", "gamma"),
		Nums:   world.ListOf[int32](1, 2, 3),
	}
	diff := row{
		Arr:    [2]string{"a", "b"},
		Packed: [2]int32{10, 20},
		Tags:   world.ListOf("alpha", "beta", "gamma"),
		Nums:   world.ListOf[int32](1, 2, 4),
	}

	assert.True(t, codec.Equal(&a, &same))
	assert.False(t, codec.Equal(&a, &diff))

	var decoded row
	require.NoError(t, codec.Decode(codec.Append(nil, &a), &decoded))
	assert.True(t, codec.Equal(&a, &decoded))

	// Encode 4 elements into an unpacked [2]string field to exercise scratch reuse across tags.
	arrField, ok := b.lock.Types[0].Field("Arr")
	require.True(t, ok)

	var oversizedUnpacked []byte
	for _, s := range []string{"one", "two", "three", "four"} {
		oversizedUnpacked = wire.PutString(oversizedUnpacked, arrField.Number, s)
	}

	require.ErrorIs(t, codec.Decode(oversizedUnpacked, &decoded), wire.ErrMalformed)

	// Encode 4 elements into a packed [2]int32 field to exercise packed overflow scratch reuse.
	packedField, ok := b.lock.Types[0].Field("Packed")
	require.True(t, ok)

	var packedBody []byte
	for _, v := range []int32{1, 2, 3, 4} {
		packedBody = protowire.AppendVarint(packedBody, protowire.EncodeZigZag(int64(v)))
	}

	oversizedPacked := protowire.AppendTag(nil, protowire.Number(packedField.Number), protowire.BytesType)
	oversizedPacked = protowire.AppendBytes(oversizedPacked, packedBody)

	require.ErrorIs(t, codec.Decode(oversizedPacked, &decoded), wire.ErrMalformed)
}
