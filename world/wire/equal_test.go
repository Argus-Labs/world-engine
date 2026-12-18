package wire_test

import (
	"bytes"
	"math"
	"reflect"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/tests/testutil"
	"github.com/argus-labs/world-engine/world"
	"github.com/argus-labs/world-engine/world/fixed"
	"github.com/argus-labs/world-engine/world/wire"
)

// Everything holds one of each shape a state type can take, with padding between fields.
type Everything struct {
	B    bool
	I8   int8
	I64  int64
	U16  uint16
	F32  float32
	Flag Flag
	F64  float64
	S    string
	E    world.Entity
	Arr  [3]Pair
	Odd  [5]uint8
	FArr [2]float32
	Leaf Leaf
	X    fixed.Fixed
	L    []float64
	LS   []string
	LL   [][]int32
	LP   []Leaf
	M    map[string]float32
	MP   map[int16]Leaf
	MM   map[world.Entity]map[string][]int8
	Bs   []byte
}

// TestEqualIsEncodingEquality: two values are equal exactly when they encode to the same bytes,
// over random values that hold NaNs of every sign and payload and both zeros. So any NaN equals
// any other NaN, and negative zero is not positive zero.
func TestEqualIsEncodingEquality(t *testing.T) {
	t.Parallel()

	b := bind(
		t,
		"eq",
		[]world.SchemaEntry{{Name: "eq.Everything", Kind: world.KindTable, Type: typeOf[Everything]()}},
	)
	codec, err := wire.CodecFor[Everything](b.catalog)
	require.NoError(t, err)

	r := testutil.NewRand(t)
	fill := &filler{r: r, rawNaN: true}
	equal, unequal := 0, 0

	for range 600 {
		var x, y Everything

		fill.fill(reflect.ValueOf(&x).Elem())

		switch r.IntN(3) {
		case 0:
			// The same value with every NaN made canonical, in storage of its own.
			require.NoError(t, codec.Decode(codec.Append(nil, &x), &y))
		case 1:
			y = x
			field := reflect.ValueOf(&y).Elem().Field(r.IntN(reflect.TypeFor[Everything]().NumField()))
			field.SetZero()
			fill.fill(field)
		default:
			fill.fill(reflect.ValueOf(&y).Elem())
		}

		same := bytes.Equal(codec.Append(nil, &x), codec.Append(nil, &y))
		require.Equal(t, same, codec.Equal(&x, &y))
		require.Equal(t, same, codec.Equal(&y, &x))

		if same {
			equal++
		} else {
			unequal++
		}
	}

	assert.Greater(t, equal, 100)
	assert.Greater(t, unequal, 100)

	negZero := math.Copysign(0, -1)
	quiet, signalling := math.Float64frombits(0x7ff8000000000000), math.Float64frombits(0xfff0000000000001)
	quiet32, payload32 := math.Float32frombits(0x7fc00000), math.Float32frombits(0xffc12345)

	assert.True(t, codec.Equal(&Everything{F64: quiet}, &Everything{F64: signalling}), "any NaN equals any NaN")
	assert.True(t, codec.Equal(&Everything{F32: quiet32}, &Everything{F32: payload32}), "any NaN equals any NaN")
	assert.True(t, codec.Equal(
		&Everything{L: []float64{quiet}, FArr: [2]float32{quiet32, 1}, M: map[string]float32{"k": quiet32}},
		&Everything{L: []float64{signalling}, FArr: [2]float32{payload32, 1}, M: map[string]float32{"k": payload32}},
	), "any NaN equals any NaN, inside collections too")
	assert.False(t, codec.Equal(&Everything{F64: quiet}, &Everything{F64: math.Inf(1)}))
	assert.False(t, codec.Equal(&Everything{F64: 0}, &Everything{F64: negZero}), "-0 is not +0")
	assert.False(t, codec.Equal(&Everything{F32: 0}, &Everything{F32: float32(negZero)}), "-0 is not +0")
	assert.False(t, codec.Equal(&Everything{L: []float64{0.0}}, &Everything{L: []float64{negZero}}))

	// Negative zero is written, and comes back as negative zero.
	var decoded Everything

	encoded := codec.Append(nil, &Everything{F64: negZero, F32: float32(negZero)})
	assert.NotEmpty(t, encoded)
	require.NoError(t, codec.Decode(encoded, &decoded))
	assert.True(t, math.Signbit(decoded.F64))
	assert.True(t, math.Signbit(float64(decoded.F32)))
}

// TestEqualTreatsEmptyAsNil: an empty slice or map is not written, so it equals a nil one, and an
// element that is empty is still an element.
func TestEqualTreatsEmptyAsNil(t *testing.T) {
	t.Parallel()

	catalog := reflectCatalog(t, tableOf[Everything]("eq.Everything", world.Public))
	codec, err := wire.CodecFor[Everything](catalog)
	require.NoError(t, err)

	assert.True(t, codec.Equal(&Everything{}, &Everything{L: []float64{}, M: map[string]float32{}, Bs: []byte{}}))
	assert.False(t, codec.Equal(&Everything{LS: []string{""}}, &Everything{}), "an empty element is an element")
	assert.False(t, codec.Equal(&Everything{M: map[string]float32{"": 0}}, &Everything{}), "a zero entry is an entry")
	assert.False(t, codec.Equal(&Everything{S: "a"}, &Everything{S: "a\x00"}), "strings by their bytes")
	assert.True(t, codec.Equal(
		&Everything{MM: map[world.Entity]map[string][]int8{1: {"a": {1, 2}}}},
		&Everything{MM: map[world.Entity]map[string][]int8{1: {"a": {1, 2}}}},
	))
	assert.False(t, codec.Equal(
		&Everything{MM: map[world.Entity]map[string][]int8{1: {"a": {1, 2}}}},
		&Everything{MM: map[world.Entity]map[string][]int8{1: {"a": {1, 3}}}},
	))
	assert.False(t, codec.Equal(
		&Everything{MM: map[world.Entity]map[string][]int8{1: {"a": {1}}}},
		&Everything{MM: map[world.Entity]map[string][]int8{2: {"a": {1}}}},
	))
}
