package wire_test

import (
	"bytes"
	"math"
	"reflect"
	"testing"
	"unsafe"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/pkg/next/cardinal"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/wire"
	"github.com/argus-labs/world-engine/pkg/testutils"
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
	E    cardinal.Entity
	Arr  [3]Pair
	Odd  [5]uint8
	FArr [2]float32
	Leaf Leaf
	L    cardinal.List[float64]
	LS   cardinal.List[string]
	LL   cardinal.List[cardinal.List[int32]]
	LP   cardinal.List[Leaf]
	M    cardinal.Map[string, float32]
	MP   cardinal.Map[int16, Leaf]
	Bs   cardinal.List[byte]
}

// TestEqualAgreesWithTheCore: the codec's Equal and the core's own comparison must be the same
// relation, or replication would skip a row the core reported as changed. The test asks the core
// twice: its comparison, SchemaEntry.Same, and its digest, which hashes exactly what the
// comparison reads, so two values of a singleton give the same digest when the core holds them
// equal. The values hold NaNs of any sign and payload, and both zeros.
func TestEqualAgreesWithTheCore(t *testing.T) {
	t.Parallel()

	shard, err := cardinal.NewShard(cardinal.ShardOptions{}, cardinal.Module("eq", cardinal.Singleton[Everything]()))
	require.NoError(t, err)

	_, catalog := bindShard(t, shard)
	codec, err := wire.CodecFor[Everything](catalog)
	require.NoError(t, err)

	digestOf := func(v Everything) uint64 {
		require.NoError(t, cardinal.SetSingleton(shard, v))
		require.Equal(t, shard.Digest(), shard.RecomputeDigest())

		return shard.Digest()
	}

	entry := &shard.Schema()[0]
	require.Equal(t, reflect.TypeFor[Everything](), entry.Type)

	check := func(a, b Everything, what string) bool {
		coreEqual := entry.Same(unsafe.Pointer(&a), unsafe.Pointer(&b))
		require.Equal(t, coreEqual, digestOf(a) == digestOf(b), "%s: the core's digest", what)
		require.Equal(t, coreEqual, codec.Equal(&a, &b), what)

		return coreEqual
	}

	r := testutils.NewRand(t)
	fill := &filler{r: r, rawNaN: true}
	equal, unequal := 0, 0

	for range 400 {
		var a, b Everything

		fill.fill(reflect.ValueOf(&a).Elem())

		switch r.IntN(4) {
		case 0:
			// The same contents in storage of their own: decoding builds every List and Map afresh.
			require.NoError(t, codec.Decode(codec.Append(nil, &a), &b))
		case 1:
			b = a
		case 2:
			// One field differs.
			b = a
			field := reflect.ValueOf(&b).Elem().Field(r.IntN(reflect.TypeFor[Everything]().NumField()))
			field.SetZero()
			fill.fill(field)
		default:
			fill.fill(reflect.ValueOf(&b).Elem())
		}

		if check(a, b, "random pair") {
			equal++
		} else {
			unequal++
		}
	}

	assert.Greater(t, equal, 50, "too few equal pairs to mean anything")
	assert.Greater(t, unequal, 50, "too few unequal pairs to mean anything")

	// The cases a comparison by == would get wrong.
	negZero := math.Copysign(0, -1)
	nan := math.Float64frombits(wire.CanonicalNaN64)

	assert.False(t, check(Everything{F64: 0}, Everything{F64: negZero}, "+0 and -0 differ"))
	assert.False(t, check(Everything{F32: 0}, Everything{F32: float32(negZero)}, "+0 and -0 differ"))
	assert.True(t, check(Everything{F64: nan}, Everything{F64: nan}, "a NaN equals itself"))
	assert.True(t, check(
		Everything{F64: nan, F32: float32(nan)},
		Everything{F64: math.Float64frombits(0xfff0000000000abc), F32: math.Float32frombits(0xffc12345)},
		"a NaN equals any other NaN"))
	assert.False(t, check(
		Everything{L: cardinal.ListOf(0.0)}, Everything{L: cardinal.ListOf(negZero)}, "-0 in a list"))
	assert.True(t, check(
		Everything{M: mapOf("k", float32(nan))}, Everything{M: mapOf("k", float32(nan))}, "NaN in a map"))
	assert.False(t, check(Everything{S: "a"}, Everything{S: "a\x00"}, "strings by their bytes"))
	assert.False(t, check(Everything{LS: cardinal.ListOf("")}, Everything{}, "an empty element is an element"))
}

// TestEqualIsEncodingEquality: two values are equal exactly when they encode to the same bytes,
// over random values that hold NaNs of every sign and payload and both zeros. So any NaN equals
// any other NaN, and negative zero is not positive zero.
func TestEqualIsEncodingEquality(t *testing.T) {
	t.Parallel()

	b := bind(
		t,
		"eq",
		[]cardinal.SchemaEntry{{Name: "eq.Everything", Kind: cardinal.KindComponent, Type: typeOf[Everything]()}},
	)
	codec, err := wire.CodecFor[Everything](b.catalog)
	require.NoError(t, err)

	r := testutils.NewRand(t)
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
		&Everything{L: cardinal.ListOf(quiet), FArr: [2]float32{quiet32, 1}, M: mapOf("k", quiet32)},
		&Everything{L: cardinal.ListOf(signalling), FArr: [2]float32{payload32, 1}, M: mapOf("k", payload32)},
	), "any NaN equals any NaN, inside collections too")
	assert.False(t, codec.Equal(&Everything{F64: quiet}, &Everything{F64: math.Inf(1)}))
	assert.False(t, codec.Equal(&Everything{F64: 0}, &Everything{F64: negZero}), "-0 is not +0")
	assert.False(t, codec.Equal(&Everything{F32: 0}, &Everything{F32: float32(negZero)}), "-0 is not +0")
	assert.False(t, codec.Equal(&Everything{L: cardinal.ListOf(0.0)}, &Everything{L: cardinal.ListOf(negZero)}))

	// Negative zero is written, and comes back as negative zero.
	var decoded Everything

	encoded := codec.Append(nil, &Everything{F64: negZero, F32: float32(negZero)})
	assert.NotEmpty(t, encoded)
	require.NoError(t, codec.Decode(encoded, &decoded))
	assert.True(t, math.Signbit(decoded.F64))
	assert.True(t, math.Signbit(float64(decoded.F32)))
}
