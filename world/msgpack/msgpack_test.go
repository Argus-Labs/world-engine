package msgpack_test

import (
	"bytes"
	"math"
	"reflect"
	"testing"
	"unsafe"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/world/msgpack"
)

type testID uint64

type stats struct {
	ATK int32
	DEF int32
}

type sampleV1 struct {
	ID    testID
	Name  string
	Flag  bool
	Score float64
	Ratio float32
	Raw   []byte
	Fixed [3]int16
	Stats stats
	Tags  []string
	Bag   map[string]int64
}

type sampleV2 struct {
	ID     testID
	Name   string
	Flag   bool
	Score  float64
	Ratio  float32
	Raw    []byte
	Fixed  [3]int16
	Stats  stats
	Tags   []string
	Bag    map[string]int64
	Shield int32
	Extra  map[string]int32
}

type enemyPosEntry struct {
	EnemyID   uint64
	X         float64
	Z         float64
	VelocityX float64
	VelocityZ float64
	FacingX   float64
	FacingZ   float64
}

type enemyPosBatch struct {
	Enemies []enemyPosEntry
}

func TestCoderRoundTripAndEvolution(t *testing.T) {
	t.Parallel()

	c1, err := msgpack.CompileTyped[sampleV1]()
	require.NoError(t, err)
	c2, err := msgpack.CompileTyped[sampleV2]()
	require.NoError(t, err)

	v2 := sampleV2{
		ID:     42,
		Name:   "hero",
		Flag:   true,
		Score:  math.NaN(),
		Ratio:  float32(math.NaN()),
		Raw:    []byte{1, 2, 3},
		Fixed:  [3]int16{-1, 0, 32000},
		Stats:  stats{ATK: 99, DEF: 12},
		Tags:   []string{"alpha", "beta"},
		Bag:    map[string]int64{"z": 1, "a": 9007199254740993},
		Shield: 500,
		Extra:  map[string]int32{"k": 7},
	}

	rawV2 := c2.Append(nil, unsafe.Pointer(&v2))

	// V2 -> V1: trailing fields skipped cleanly.
	var gotV1 sampleV1

	r := msgpack.NewReader(rawV2)
	require.NoError(t, c1.DecodeFrom(&r, unsafe.Pointer(&gotV1)))
	assert.Zero(t, r.Rem())
	assert.Equal(t, testID(42), gotV1.ID)
	assert.Equal(t, "hero", gotV1.Name)
	assert.True(t, gotV1.Flag)
	assert.True(t, math.IsNaN(gotV1.Score))
	assert.True(t, math.IsNaN(float64(gotV1.Ratio)))
	assert.Equal(t, []byte{1, 2, 3}, gotV1.Raw)
	assert.Equal(t, [3]int16{-1, 0, 32000}, gotV1.Fixed)
	assert.Equal(t, stats{ATK: 99, DEF: 12}, gotV1.Stats)
	assert.Equal(t, []string{"alpha", "beta"}, gotV1.Tags)
	assert.Equal(t, map[string]int64{"z": 1, "a": 9007199254740993}, gotV1.Bag)

	// V1 -> V2: missing trailing fields zero-filled, missing map initialized non-nil.
	rawV1 := c1.Append(nil, unsafe.Pointer(&gotV1))

	var gotV2 sampleV2
	require.NoError(t, c2.Decode(rawV1, unsafe.Pointer(&gotV2)))
	assert.Equal(t, int32(0), gotV2.Shield)
	require.NotNil(t, gotV2.Extra)
	gotV2.Extra["write"] = 1

	// Deterministic map key ordering & canonical NaN equality.
	a := sampleV1{Score: math.Float64frombits(0xfff8000000000001), Bag: map[string]int64{"b": 2, "a": 1}}
	b := sampleV1{Score: math.Float64frombits(0x7ff8000000000002), Bag: map[string]int64{"a": 1, "b": 2}}
	assert.True(t, c1.EqualPtr(unsafe.Pointer(&a), unsafe.Pointer(&b)))
}

func TestUntrustedInputBoundsAndDepth(t *testing.T) {
	t.Parallel()

	c, err := msgpack.CompileTyped[sampleV1]()
	require.NoError(t, err)

	for _, tc := range []struct {
		name string
		raw  []byte
		want error
	}{
		{"huge_array32", []byte{0xdd, 0xff, 0xff, 0xff, 0xff}, msgpack.ErrLengthBound},
		{"huge_array16", []byte{0xdc, 0xff, 0xff, 0x01}, msgpack.ErrLengthBound},
		{
			"huge_map32",
			[]byte{
				0x9a, 0x01, 0xa0, 0xc2,
				0xcb, 0, 0, 0, 0, 0, 0, 0, 0,
				0xca, 0, 0, 0, 0,
				0xc4, 0, 0x90, 0x92, 0, 0, 0x90,
				0xdf, 0xff, 0xff, 0xff, 0xff,
			},
			msgpack.ErrLengthBound,
		},
		{"huge_str32", []byte{0x92, 0x01, 0xdb, 0xff, 0xff, 0xff, 0xff}, msgpack.ErrLengthBound},
		{"truncated", []byte{0x92, 0xcf, 0x01, 0x02}, msgpack.ErrTruncated},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			var dst sampleV1

			err := c.Decode(tc.raw, unsafe.Pointer(&dst))
			require.ErrorIs(t, err, tc.want)
		})
	}

	deep := append(bytes.Repeat([]byte{0x91}, msgpack.MaxDepth+5), 0x01)
	r := msgpack.NewReader(deep)
	require.ErrorIs(t, r.Skip(), msgpack.ErrMaxDepth)
}

func TestSchemaBuildAndAppendOnlyCheck(t *testing.T) {
	t.Parallel()

	opts := msgpack.SchemaOptions{IDType: reflect.TypeFor[testID]()}
	s1, err := msgpack.BuildSchema([]msgpack.Registration{
		{
			Name:      "game.Sample",
			Kind:      msgpack.KindSyncMap,
			KeyType:   reflect.TypeFor[testID](),
			ValueType: reflect.TypeFor[sampleV1](),
		},
		{Name: "host.Secret", Kind: msgpack.KindInput, ValueType: reflect.TypeFor[stats]()},
	}, opts)
	require.NoError(t, err)
	require.Len(t, s1.Types, 1, "KindInput must not enter client schema")
	assert.Equal(t, "id", s1.Types[0].KeyType.Kind)
	assert.Equal(t, msgpack.TypeID("game.Sample"), s1.Types[0].TypeID)
	require.Len(t, s1.Nested, 1)
	assert.Equal(t, "stats", s1.Nested[0].Name)

	// Append trailing fields: compatible, old hash moves into AcceptedHashes.
	s2Raw, err := msgpack.BuildSchema([]msgpack.Registration{
		{
			Name:      "game.Sample",
			Kind:      msgpack.KindSyncMap,
			KeyType:   reflect.TypeFor[testID](),
			ValueType: reflect.TypeFor[sampleV2](),
		},
	}, opts)
	require.NoError(t, err)

	s2, err := msgpack.CheckCompatibility(s1, s2Raw, false)
	require.NoError(t, err)
	assert.Equal(t, uint64(2), s2.SchemaRevision)
	assert.True(t, s2.Accepts(s2.SchemaHash))
	assert.True(t, s2.Accepts(s1.SchemaHash))

	// Removing trailing fields (V2 -> V1) is breaking unless --breaking.
	_, err = msgpack.CheckCompatibility(s2, s1, false)
	require.ErrorIs(t, err, msgpack.ErrBreakingSchema)

	s3, err := msgpack.CheckCompatibility(s2, s1, true)
	require.NoError(t, err)
	assert.Empty(t, s3.AcceptedHashes)
	assert.Equal(t, uint64(3), s3.SchemaRevision)

	// JSON round-trip.
	raw, err := s2.MarshalJSONIndent()
	require.NoError(t, err)
	parsed, err := msgpack.ParseSchema(raw)
	require.NoError(t, err)
	assert.Equal(t, s2, parsed)
}

func TestEncodeAllocationsZero(t *testing.T) {
	c, err := msgpack.CompileTyped[enemyPosBatch]()
	require.NoError(t, err)

	batch := enemyPosBatch{Enemies: make([]enemyPosEntry, 250)}
	for i := range batch.Enemies {
		batch.Enemies[i] = enemyPosEntry{EnemyID: uint64(i + 1), X: 1.5, Z: -2.5}
	}

	buf := make([]byte, 0, 32<<10)
	buf = c.Append(buf[:0], unsafe.Pointer(&batch))
	require.NotEmpty(t, buf)

	allocs := testing.AllocsPerRun(50, func() {
		buf = c.Append(buf[:0], unsafe.Pointer(&batch))
	})
	assert.Zero(t, allocs)
}
