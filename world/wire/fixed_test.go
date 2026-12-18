package wire_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protowire"

	"github.com/argus-labs/world-engine/world"
	"github.com/argus-labs/world-engine/world/fixed"
	"github.com/argus-labs/world-engine/world/wire"
)

type priced struct {
	Price  fixed.Fixed
	Prices []fixed.Fixed
	Pair   [2]fixed.Fixed
	ByName map[string]fixed.Fixed
	// Plain is an int64 that is not Fixed, and so a zigzag varint.
	Plain int64
}

// TestFixedTravelsAsSfixed64: a fixed-point number is a wire primitive, written as its 64 bits and
// not as a varint, wherever it appears: a field, a packed list, an array, a map value.
func TestFixedTravelsAsSfixed64(t *testing.T) {
	t.Parallel()

	catalog := reflectCatalog(t, tableOf[priced]("shop.Priced", world.Private))
	assert.Contains(t, catalog.LockText(), `table shop.Priced = 1 {
  Price fixed = 1
  Prices list<fixed> = 2
  Pair array<2,fixed> = 3
  ByName map<string,fixed> = 4
  Plain sint64 = 5
}`)

	codec, err := wire.CodecFor[priced](catalog)
	require.NoError(t, err)

	up, down := fixed.FromRatio(3, 2), fixed.FromRatio(-3, 2)
	value := priced{
		Price: down, Prices: []fixed.Fixed{up, 0, down}, Pair: [2]fixed.Fixed{0, up},
		ByName: map[string]fixed.Fixed{"k": down}, Plain: -1,
	}

	fixed64 := func(b []byte, v fixed.Fixed) []byte {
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

	encoded := codec.Append(nil, &value)
	assert.Equal(t, want, encoded)

	var decoded priced

	require.NoError(t, codec.Decode(encoded, &decoded))
	assert.Equal(t, value, decoded)

	other := decoded
	other.Price++
	assert.False(t, codec.Equal(&value, &other))

	// Zero is not written.
	assert.Empty(t, codec.Append(nil, &priced{}))

	// A fixed-point field sent as a varint is the wrong wire type.
	varint := protowire.AppendVarint(protowire.AppendTag(nil, 1, protowire.VarintType), 3)
	require.ErrorIs(t, codec.Decode(varint, &decoded), wire.ErrMalformed)
}
