package cardinal

import (
	"bytes"
	"errors"
	"maps"
	"math"
	"strconv"
	"testing"
	"time"

	"github.com/argus-labs/world-engine/pkg/immutable"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/vmihailenco/msgpack/v5"
)

type payload struct {
	ID       uint64         `msgpack:"id"`
	Ints     []int          `msgpack:"ints,omitempty"`
	Metadata map[string]int `msgpack:"metadata,omitempty"`
}

func (payload) Name() string { return "payload" }

func TestSerializeRoundTrip(t *testing.T) {
	t.Parallel()

	want := payload{ID: 18446744073709551615, Ints: []int{-19, 37}, Metadata: map[string]int{"score": 81}}
	data, err := serializeValue(want)
	require.NoError(t, err)

	var got payload
	require.NoError(t, deserializeValue(data, &got))
	require.Equal(t, want, got)

	// Omitted fields must not retain values from the previous decode.
	data, err = serializeValue(payload{ID: 9007199254740993})
	require.NoError(t, err)
	require.NoError(t, deserializeValue(data, &got))
	require.Equal(t, payload{ID: 9007199254740993}, got)
}

func TestDeserializeRejectsMalformedInput(t *testing.T) {
	t.Parallel()

	for _, data := range [][]byte{
		nil,
		{0x81, 0xa2, 'i', 'd'}, // Truncated value.
		// Historical regression: BIN8 into []int panics inside msgpack.Unmarshal.
		{0x81, 0xa4, 'i', 'n', 't', 's', 0xc4, 0x03, 'a', 'b', 'c'},
		// Decode one field successfully before failing on the next.
		{0x82, 0xa2, 'i', 'd', 0x07, 0xa4, 'i', 'n', 't', 's', 0xc4, 0x03, 'a', 'b', 'c'},
	} {
		got := payload{ID: 93, Ints: []int{11}, Metadata: map[string]int{"keep": 42}}
		require.ErrorContains(t, deserializeValue(data, &got), "failed to deserialize")
		require.Equal(t, payload{ID: 93, Ints: []int{11}, Metadata: map[string]int{"keep": 42}}, got)
	}

	for _, target := range []any{nil, payload{}, (*payload)(nil)} {
		require.ErrorContains(t, deserializeValue([]byte{0x80}, target), "non-nil pointer")
	}
}

func TestDeserializeRejectsDeepNesting(t *testing.T) {
	t.Parallel()
	// nested returns a payload nested depth levels deep: the payload map, then an unknown field of
	// one-element arrays, which msgpack would skip by recursing once per level.
	nested := func(depth int) []byte {
		data := []byte{0x82, 0xa2, 'i', 'd', 0x07, 0xa4, 'j', 'u', 'n', 'k'}
		data = append(data, bytes.Repeat([]byte{0x91}, depth-2)...) // fixarray of one item

		return append(data, 0x90) // empty fixarray
	}

	var got payload
	require.NoError(t, deserializeValue(nested(10000), &got))
	assert.Equal(t, payload{ID: 7}, got)

	for _, depth := range []int{10001, 10_000_000} {
		kept := payload{ID: 93}
		require.ErrorContains(t, deserializeValue(nested(depth), &kept), "nesting exceeds 10000 levels")
		assert.Equal(t, payload{ID: 93}, kept)
	}
}

type mapPayload struct {
	Scores map[string]int
	Nested map[int32]map[string]bool
	Inner  *payload
}

func (mapPayload) Name() string { return "map_payload" }

func TestSerializeEncodesMapsInStableOrder(t *testing.T) {
	t.Parallel()

	want := mapPayload{
		Scores: map[string]int{},
		Nested: map[int32]map[string]bool{},
		Inner:  &payload{ID: 1, Metadata: map[string]int{}},
	}

	for i := range 32 {
		key := strconv.Itoa(i)
		want.Scores[key] = i
		want.Nested[int32(i-16)] = map[string]bool{key: true, "x" + key: false}
		want.Inner.Metadata[key] = -i
	}

	first, err := serializeValue(want)
	require.NoError(t, err)

	for range 20 {
		again, err := serializeValue(want)
		require.NoError(t, err)
		require.Equal(t, first, again, "equal maps must encode to equal bytes")
	}

	var got mapPayload
	require.NoError(t, deserializeValue(first, &got))
	assert.Equal(t, want, got)
}

// decodedFirstScores belongs to TestSerializeAfterDeserializeEncodesMapsInStableOrder alone, so no
// other test can prepare it first.
type decodedFirstScores map[string]int

type decodedFirstPayload struct{ Scores decodedFirstScores }

func (decodedFirstPayload) Name() string { return "decoded_first_payload" }

func TestSerializeAfterDeserializeEncodesMapsInStableOrder(t *testing.T) {
	t.Parallel()
	// map[string]any rather than map[string]int: encoding a type with msgpack directly while a
	// parallel test registers it can overwrite the registration with msgpack's default encoder.
	scores := map[string]any{}
	for i := range 32 {
		scores[strconv.Itoa(i)] = i
	}
	// Decode the type before anything has serialized or registered it.
	data, err := msgpack.Marshal(map[string]any{"Scores": scores})
	require.NoError(t, err)

	var got decodedFirstPayload
	require.NoError(t, deserializeValue(data, &got))

	first, err := serializeValue(got)
	require.NoError(t, err)

	for range 20 {
		again, err := serializeValue(got)
		require.NoError(t, err)
		require.Equal(t, first, again, "equal maps must encode to equal bytes")
	}
}

// The early* types belong to the tests that encode or decode them with msgpack directly before
// cardinal prepares them, so no other test can prepare them first. msgpack caches the codecs of a
// struct's fields, and of a pointer's element, on first use.
type (
	earlyScores    map[string]int
	earlyPtrScores map[string]int
	earlyHolder    struct{ M earlyScores }
	earlyPtrHolder struct{ P *earlyPtrScores }
	earlyMapRoot   struct {
		H earlyHolder
		P earlyPtrHolder
	}
)

func (earlyMapRoot) Name() string { return "early_map_root" }

func TestSerializeEncodesMapsInStableOrderAfterDirectMsgpackUse(t *testing.T) {
	t.Parallel()

	scores, ptrScores := earlyScores{}, earlyPtrScores{}
	for i := range 64 {
		scores[strconv.Itoa(i)] = i
		ptrScores[strconv.Itoa(i)] = -i
	}

	// Game code encodes the nested types with msgpack before cardinal prepares them.
	_, err := msgpack.Marshal(earlyHolder{M: scores})
	require.NoError(t, err)
	_, err = msgpack.Marshal(earlyPtrHolder{P: &ptrScores})
	require.NoError(t, err)

	value := earlyMapRoot{H: earlyHolder{M: scores}, P: earlyPtrHolder{P: &ptrScores}}
	first, err := serializeValue(value)
	require.NoError(t, err)

	for range 20 {
		again, err := serializeValue(value)
		require.NoError(t, err)
		require.Equal(t, first, again, "equal maps must encode to equal bytes")
	}
}

type (
	earlyLevel     uint8
	earlyPtrLevel  uint8
	earlyLevels    struct{ L earlyLevel }
	earlyPtrLevels struct{ P *earlyPtrLevel }
	earlyIntRoot   struct {
		H earlyLevels
		P earlyPtrLevels
	}
)

func (earlyIntRoot) Name() string { return "early_int_root" }

func TestDeserializeRejectsOutOfRangeIntegersAfterDirectMsgpackUse(t *testing.T) {
	t.Parallel()

	// Game code decodes the nested types with msgpack before cardinal prepares them.
	small, err := msgpack.Marshal(map[string]any{"L": 1, "P": 1})
	require.NoError(t, err)
	require.NoError(t, msgpack.Unmarshal(small, &earlyLevels{}))
	require.NoError(t, msgpack.Unmarshal(small, &earlyPtrLevels{}))

	for _, wire := range []map[string]any{
		{"H": map[string]any{"L": 300}},
		{"P": map[string]any{"P": 300}},
	} {
		data, err := msgpack.Marshal(wire)
		require.NoError(t, err)

		var got earlyIntRoot
		assert.ErrorContains(t, deserializeValue(data, &got), "300 is out of range", "%v", wire)
	}
}

type timesPayload struct {
	At     time.Time
	List   []time.Time
	ByKey  map[string]time.Time
	Ptr    *time.Time
	NilPtr *time.Time
	Frozen immutable.Slice[time.Time]
	Table  immutable.Map[string, time.Time]
}

func (timesPayload) Name() string { return "times_payload" }

// Not parallel: it sets [time.Local], as on a host in another time zone. Setting TZ would not
// work, since the time package reads it only once.
func TestDeserializeDecodesTimesInUTC(t *testing.T) {
	prevLocal := time.Local
	time.Local = time.FixedZone("UTC+9", 9*60*60) //nolint:reassign // The test simulates the host's zone.

	t.Cleanup(func() { time.Local = prevLocal }) //nolint:reassign // Restores the host's zone.

	noon := time.Date(2026, time.January, 1, 12, 0, 0, 5, time.UTC) // 64-bit timestamp
	second := time.Unix(1_700_000_000, 0).UTC()                     // 32-bit timestamp
	early := time.Date(1960, time.March, 4, 5, 6, 7, 8, time.UTC)   // 96-bit timestamp
	now := time.Now()                                               // local, with a monotonic clock reading
	nowUTC := now.Round(0).UTC()

	data, err := serializeValue(timesPayload{
		At:     noon,
		List:   []time.Time{noon, second, early, now},
		ByKey:  map[string]time.Time{"now": now},
		Ptr:    &now,
		Frozen: immutable.SliceOf(now),
		Table:  immutable.MapFrom(maps.All(map[string]time.Time{"noon": noon})),
	})
	require.NoError(t, err)

	var got timesPayload
	require.NoError(t, deserializeValue(data, &got))

	assert.Equal(t, timesPayload{
		At:     noon,
		List:   []time.Time{noon, second, early, nowUTC},
		ByKey:  map[string]time.Time{"now": nowUTC},
		Ptr:    &nowUTC,
		Frozen: immutable.SliceOf(nowUTC),
		Table:  immutable.MapFrom(maps.All(map[string]time.Time{"noon": noon})),
	}, got)
	//nolint:staticcheck,testifylint // == is the point: it compares location and monotonic reading too.
	assert.True(t, got.At == noon, "a UTC time decodes identical, location included")
	assert.Equal(t, 12, got.At.Hour())

	data, err = msgpack.Marshal(map[string]any{"At": nil})
	require.NoError(t, err)

	got = timesPayload{At: noon}
	require.NoError(t, deserializeValue(data, &got))
	assert.True(t, got.At.IsZero())
}

// inventory has only a helper method, so it still gets the sorted map encoder.
type inventory map[string]int

func (i inventory) Total() int {
	total := 0
	for _, n := range i {
		total += n
	}

	return total
}

// ownCodecMap encodes itself through a pointer receiver, which the sorted map encoder must not
// replace.
type ownCodecMap map[string]int

func (*ownCodecMap) EncodeMsgpack(e *msgpack.Encoder) error { return e.EncodeString("own codec") }

type namedMapPayload struct {
	Items inventory
	Own   ownCodecMap
}

func (namedMapPayload) Name() string { return "named_map_payload" }

func TestSerializeKeepsOwnMapCodec(t *testing.T) {
	t.Parallel()

	p := &namedMapPayload{Items: inventory{}, Own: ownCodecMap{"a": 1}}
	for i := range 32 {
		p.Items[strconv.Itoa(i)] = i
	}

	first, err := serializeValue(p) // through a pointer, so Own is addressable
	require.NoError(t, err)
	assert.Contains(t, string(first), "own codec")

	for range 20 {
		again, err := serializeValue(p)
		require.NoError(t, err)
		require.Equal(t, first, again, "a map type with only helper methods must encode in a stable order")
	}
}

type meters float32

type floatPayload struct {
	Plain  float32
	Named  meters
	Ptr    *float32
	List   []float32
	Arr    [2]meters
	ByKey  map[string]meters
	Frozen immutable.Slice[meters]
	Bare   immutable.Slice[float32]
	Table  immutable.Map[string, float32]
}

func (floatPayload) Name() string { return "float_payload" }

func TestDeserializeWidensFloat32(t *testing.T) {
	t.Parallel()
	registerCodec[floatPayload]()

	// 64-bit floats, as sent by JSON-fed tools and C# double fields.
	data, err := msgpack.Marshal(map[string]any{
		"Plain":  2.25,
		"Named":  2.5,
		"Ptr":    2.75,
		"List":   []float64{3.25},
		"Arr":    []float64{3.5, 3.75},
		"ByKey":  map[string]float64{"x": 4.25},
		"Frozen": []float64{4.5},
		"Bare":   []float64{4.75},
		"Table":  map[string]float64{"y": 5.25},
	})
	require.NoError(t, err)

	var got floatPayload
	require.NoError(t, deserializeValue(data, &got))

	ptr := float32(2.75)
	require.Equal(t, floatPayload{
		Plain:  2.25,
		Named:  2.5,
		Ptr:    &ptr,
		List:   []float32{3.25},
		Arr:    [2]meters{3.5, 3.75},
		ByKey:  map[string]meters{"x": 4.25},
		Frozen: immutable.SliceOf[meters](4.5),
		Bare:   immutable.SliceOf[float32](4.75),
		Table:  immutable.MapFrom(maps.All(map[string]float32{"y": 5.25})),
	}, got)

	data, err = msgpack.Marshal(map[string]any{"Plain": 1e39})
	require.NoError(t, err)
	require.ErrorContains(t, deserializeValue(data, &got), "overflows float32")
}

func TestSerializeKeepsFloat32Width(t *testing.T) {
	t.Parallel()
	registerCodec[floatPayload]()

	data, err := serializeValue(floatPayload{Plain: 1.5, Named: 2.5})
	require.NoError(t, err)

	var raw map[string]any
	require.NoError(t, msgpack.Unmarshal(data, &raw))
	assert.IsType(t, float32(0), raw["Plain"])
	assert.IsType(t, float32(0), raw["Named"])
}

// percent decodes itself and rejects negative values.
type percent float32

func (p *percent) DecodeMsgpack(d *msgpack.Decoder) error {
	f, err := d.DecodeFloat32()
	if err != nil {
		return err
	}

	if f < 0 {
		return errors.New("negative percent")
	}

	*p = percent(f)

	return nil
}

type percentPayload struct{ Share percent }

func (percentPayload) Name() string { return "percent_payload" }

func TestRegisterKeepsCustomFloat32Decoder(t *testing.T) {
	t.Parallel()
	registerCodec[percentPayload]()

	data, err := msgpack.Marshal(map[string]any{"Share": float32(-1)})
	require.NoError(t, err)

	var got percentPayload
	require.ErrorContains(t, deserializeValue(data, &got), "negative percent")
}

type kilograms float64

type unsignedFloatPayload struct {
	Single float32
	Double float64
	Named  kilograms
	Ptr    *float64
	List   []float64
	Frozen immutable.Slice[float64]
	Table  immutable.Map[string, float64]
}

func (unsignedFloatPayload) Name() string { return "unsigned_float_payload" }

// msgpack on its own reads an integer into a float through int64, so a uint64 above
// [math.MaxInt64] came out negative.
func TestDeserializeKeepsLargeUnsignedIntegersPositiveInFloats(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		wire any
		want float64
	}{
		{uint64(1 << 63), 1 << 63},
		{uint64(math.MaxUint64), math.MaxUint64},
		{uint64(42), 42},
		{int64(math.MinInt64), math.MinInt64},
		{float64(1 << 63), 1 << 63},
	} {
		data, err := msgpack.Marshal(map[string]any{
			"Single": tc.wire,
			"Double": tc.wire,
			"Named":  tc.wire,
			"Ptr":    tc.wire,
			"List":   []any{tc.wire},
			"Frozen": []any{tc.wire},
			"Table":  map[string]any{"x": tc.wire},
		})
		require.NoError(t, err)

		var got unsignedFloatPayload
		require.NoError(t, deserializeValue(data, &got), "%T(%v)", tc.wire, tc.wire)

		ptr := tc.want
		assert.Equal(t, unsignedFloatPayload{
			Single: float32(tc.want),
			Double: tc.want,
			Named:  kilograms(tc.want),
			Ptr:    &ptr,
			List:   []float64{tc.want},
			Frozen: immutable.SliceOf(tc.want),
			Table:  immutable.MapFrom(maps.All(map[string]float64{"x": tc.want})),
		}, got, "%T(%v)", tc.wire, tc.wire)
	}
}

type level uint8

type intPayload struct {
	Small  uint8
	Tiny   int8
	Big    uint64
	Wide   int64
	Level  level
	ByKey  map[uint16]int32
	List   []int16
	Pair   [2]uint16
	Frozen immutable.Slice[uint32]
}

func (intPayload) Name() string { return "int_payload" }

func TestDeserializeRejectsOutOfRangeIntegers(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		field string
		value any
	}{
		{"Small", 256},
		{"Small", -1},
		{"Tiny", 128},
		{"Tiny", -129},
		{"Big", -1},
		{"Wide", uint64(math.MaxInt64) + 1},
		{"Level", 256},
		{"ByKey", map[int]int{65536: 0}},
		{"ByKey", map[int]int64{0: math.MaxInt32 + 1}},
		{"List", []int{math.MinInt16 - 1}},
		{"Pair", []int{0, 65536}},
		{"Frozen", []int{-1}},
	} {
		data, err := msgpack.Marshal(map[string]any{tc.field: tc.value})
		require.NoError(t, err)

		kept := intPayload{Small: 7}
		err = deserializeValue(data, &kept)
		require.ErrorContains(t, err, "out of range", "%s = %v", tc.field, tc.value)
		require.Equal(t, intPayload{Small: 7}, kept)
	}

	// Each type's own bounds still decode.
	data, err := msgpack.Marshal(map[string]any{
		"Small":  255,
		"Tiny":   -128,
		"Big":    uint64(math.MaxUint64),
		"Wide":   int64(math.MinInt64),
		"Level":  255,
		"ByKey":  map[int]int32{65535: math.MinInt32},
		"List":   []int{math.MaxInt16},
		"Pair":   []int{0, math.MaxUint16},
		"Frozen": []uint32{math.MaxUint32},
	})
	require.NoError(t, err)

	var got intPayload
	require.NoError(t, deserializeValue(data, &got))
	require.Equal(t, intPayload{
		Small:  255,
		Tiny:   -128,
		Big:    math.MaxUint64,
		Wide:   math.MinInt64,
		Level:  255,
		ByKey:  map[uint16]int32{65535: math.MinInt32},
		List:   []int16{math.MaxInt16},
		Pair:   [2]uint16{0, math.MaxUint16},
		Frozen: immutable.SliceOf[uint32](math.MaxUint32),
	}, got)
}

type mapKeyPayload struct{ ByKey immutable.Map[uint8, string] }

func (mapKeyPayload) Name() string { return "map_key_payload" }

// immutable.Map decodes its own keys, so the range check must reach them as it reaches Go map keys.
func TestDeserializeRejectsOutOfRangeImmutableMapKeys(t *testing.T) {
	t.Parallel()

	for _, key := range []int{256, -1} {
		data, err := msgpack.Marshal(map[string]any{"ByKey": map[int]string{key: "x"}})
		require.NoError(t, err)

		var got mapKeyPayload
		require.ErrorContains(t, deserializeValue(data, &got), "out of range", "key %d", key)
	}

	data, err := msgpack.Marshal(map[string]any{"ByKey": map[int]string{0: "min", 255: "max"}})
	require.NoError(t, err)

	var got mapKeyPayload
	require.NoError(t, deserializeValue(data, &got))
	require.Equal(t, map[uint8]string{0: "min", 255: "max"}, maps.Collect(got.ByKey.All()))
}

type unsupportedPayload struct{ Channel chan int }

func (unsupportedPayload) Name() string { return "unsupported" }

func TestSerializeReportsUnsupportedType(t *testing.T) {
	t.Parallel()

	_, err := serializeValue(unsupportedPayload{Channel: make(chan int)})
	require.ErrorContains(t, err, "failed to serialize")
}
