package wire

import (
	"reflect"
	"testing"
	"unsafe"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protowire"

	"github.com/argus-labs/world-engine/pkg/next/cardinal"
)

// Fixed stands in for fixed.Fixed, which the wire layer recognises by package path and name
// without importing it. The test points the describer at this package instead.
type Fixed int64

type priced struct {
	Price  Fixed
	Prices cardinal.List[Fixed]
	Pair   [2]Fixed
	ByName cardinal.Map[string, Fixed]
	// Plain is an int64 that is not Fixed, and so a zigzag varint.
	Plain int64
}

// TestFixedTravelsAsSfixed64: a fixed-point number is a wire primitive, written as its 64 bits and
// not as a varint, wherever it appears: a field, a packed list, an array, a map value.
func TestFixedTravelsAsSfixed64(t *testing.T) {
	t.Parallel()

	d := newDescriber()
	d.fixed = reflect.TypeFor[Fixed]().PkgPath()

	decl := Decl{Name: "shop.Priced", Kind: KindComponent, Type: d.describe(reflect.TypeFor[priced]())}

	schema, err := Build([]Decl{decl})
	require.NoError(t, err)

	lock := NewLock(schema)
	assert.Contains(t, string(lock.Format()), `component shop.Priced = 1 {
  Price fixed = 1
  Prices list<fixed> = 2
  Pair array<2,fixed> = 3
  ByName map<string,fixed> = 4
  Plain sint64 = 5
}`)

	reparsed, err := ParseLock(string(lock.Format()))
	require.NoError(t, err)
	assert.Equal(t, lock.Hash(), reparsed.Hash())

	c, err := newCoderCompiler(lock).registered(decl)
	require.NoError(t, err)

	codec := c.rowCodec()

	// 1.5 and -1.5 in Q32.32.
	const up, down = Fixed(3 << 31), Fixed(-3 << 31)

	value := priced{Price: down, Prices: cardinal.ListOf(up, 0, down), Pair: [2]Fixed{0, up}, Plain: -1}
	value.ByName.Set("k", down)

	fixed64 := func(b []byte, v Fixed) []byte {
		return protowire.AppendFixed64(b, uint64(v))
	}

	var want []byte

	want = fixed64(protowire.AppendTag(want, 1, protowire.Fixed64Type), down)
	want = protowire.AppendBytes(
		protowire.AppendTag(want, 2, protowire.BytesType),
		fixed64(fixed64(fixed64(nil, up), 0), down),
	)
	want = protowire.AppendBytes(protowire.AppendTag(want, 3, protowire.BytesType), fixed64(fixed64(nil, 0), up))

	entry := protowire.AppendString(protowire.AppendTag(nil, 1, protowire.BytesType), "k")
	entry = fixed64(protowire.AppendTag(entry, 2, protowire.Fixed64Type), down)
	want = protowire.AppendBytes(protowire.AppendTag(want, 4, protowire.BytesType), entry)
	want = protowire.AppendVarint(protowire.AppendTag(want, 5, protowire.VarintType), protowire.EncodeZigZag(-1))

	encoded := codec.Append(nil, unsafe.Pointer(&value))
	assert.Equal(t, want, encoded)

	var decoded priced

	require.NoError(t, codec.Decode(encoded, unsafe.Pointer(&decoded)))
	assert.True(t, codec.Equal(unsafe.Pointer(&value), unsafe.Pointer(&decoded)))
	assert.Equal(t, down, decoded.Price)
	assert.Equal(t, [2]Fixed{0, up}, decoded.Pair)

	other := decoded
	other.Price++
	assert.False(t, codec.Equal(unsafe.Pointer(&value), unsafe.Pointer(&other)))

	// Zero is not written.
	assert.Empty(t, codec.Append(nil, unsafe.Pointer(&priced{})))

	// A fixed-point field sent as a varint is the wrong wire type.
	varint := protowire.AppendVarint(protowire.AppendTag(nil, 1, protowire.VarintType), 3)
	require.ErrorIs(t, codec.Decode(varint, unsafe.Pointer(&decoded)), ErrMalformed)
}
