package schema_test

import (
	"bytes"
	"errors"
	"maps"
	"math"
	"reflect"
	"strconv"
	"sync"
	"testing"

	"github.com/argus-labs/world-engine/pkg/cardinal/internal/schema"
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
	data, err := schema.Serialize(want)
	require.NoError(t, err)

	var got payload
	require.NoError(t, schema.Deserialize(data, &got))
	require.Equal(t, want, got)

	// Omitted fields must not retain values from the previous decode.
	data, err = schema.Serialize(payload{ID: 9007199254740993})
	require.NoError(t, err)
	require.NoError(t, schema.Deserialize(data, &got))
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
		require.ErrorContains(t, schema.Deserialize(data, &got), "failed to deserialize")
		require.Equal(t, payload{ID: 93, Ints: []int{11}, Metadata: map[string]int{"keep": 42}}, got)
	}

	for _, target := range []any{nil, payload{}, (*payload)(nil)} {
		require.ErrorContains(t, schema.Deserialize([]byte{0x80}, target), "non-nil pointer")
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
	require.NoError(t, schema.Deserialize(nested(10000), &got))
	assert.Equal(t, payload{ID: 7}, got)

	for _, depth := range []int{10001, 10_000_000} {
		kept := payload{ID: 93}
		require.ErrorContains(t, schema.Deserialize(nested(depth), &kept), "nesting exceeds 10000 levels")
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

	first, err := schema.Serialize(want)
	require.NoError(t, err)

	for range 20 {
		again, err := schema.Serialize(want)
		require.NoError(t, err)
		require.Equal(t, first, again, "equal maps must encode to equal bytes")
	}

	var got mapPayload
	require.NoError(t, schema.Deserialize(first, &got))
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
	require.NoError(t, schema.Deserialize(data, &got))

	first, err := schema.Serialize(got)
	require.NoError(t, err)

	for range 20 {
		again, err := schema.Serialize(got)
		require.NoError(t, err)
		require.Equal(t, first, again, "equal maps must encode to equal bytes")
	}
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

	first, err := schema.Serialize(p) // through a pointer, so Own is addressable
	require.NoError(t, err)
	assert.Contains(t, string(first), "own codec")

	for range 20 {
		again, err := schema.Serialize(p)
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
	schema.Register[floatPayload]()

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
	require.NoError(t, schema.Deserialize(data, &got))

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
	require.ErrorContains(t, schema.Deserialize(data, &got), "overflows float32")
}

func TestSerializeKeepsFloat32Width(t *testing.T) {
	t.Parallel()
	schema.Register[floatPayload]()

	data, err := schema.Serialize(floatPayload{Plain: 1.5, Named: 2.5})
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
	schema.Register[percentPayload]()

	data, err := msgpack.Marshal(map[string]any{"Share": float32(-1)})
	require.NoError(t, err)

	var got percentPayload
	require.ErrorContains(t, schema.Deserialize(data, &got), "negative percent")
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
		require.NoError(t, schema.Deserialize(data, &got), "%T(%v)", tc.wire, tc.wire)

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
		err = schema.Deserialize(data, &kept)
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
	require.NoError(t, schema.Deserialize(data, &got))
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
		require.ErrorContains(t, schema.Deserialize(data, &got), "out of range", "key %d", key)
	}

	data, err := msgpack.Marshal(map[string]any{"ByKey": map[int]string{0: "min", 255: "max"}})
	require.NoError(t, err)

	var got mapKeyPayload
	require.NoError(t, schema.Deserialize(data, &got))
	require.Equal(t, map[uint8]string{0: "min", 255: "max"}, maps.Collect(got.ByKey.All()))
}

type unsupportedPayload struct{ Channel chan int }

func (unsupportedPayload) Name() string { return "unsupported" }

func TestSerializeReportsUnsupportedType(t *testing.T) {
	t.Parallel()

	_, err := schema.Serialize(unsupportedPayload{Channel: make(chan int)})
	require.ErrorContains(t, err, "failed to serialize")
}

type dynamicPayload struct{ Data any }

func (dynamicPayload) Name() string { return "dynamic_payload" }

// The map types below are each used by one test case alone. msgpack's codec registry is global, so a
// map type another test declares statically would already have the sorted encoder, and the case
// could pass without the fix.
type (
	heldScores    map[string]int
	listedScores  map[string]int16
	tableScores   map[string]uint32
	tableOfAny    map[string]any
	pointedScores map[int64]string
	frozenScores  map[string]int8
	arrayScores   map[string]uint8
	keyScores     map[string]float64
	headScores    map[int8]string
	tailScores    map[int16]string
	inlineScores  map[uint8]string
	pointedFrozen map[string]uint16
	pointedTable  map[uint32]string
	secondScores  map[uint64]string
	anyTwin       map[string]int64 // held behind an interface
	typedTwin     map[string]int64 // declared in typedPayload, so registered statically
	parallelScore map[string]int
)

type heldByPointer struct{ Value any }

type heldByKey struct{ Value any }

type immutablePointer struct{ Table *immutable.Map[string, any] }

// sharesAddress starts with First, so a pointer to it and a pointer to First share an address.
type sharesAddress struct {
	First  heldByPointer
	Second any
}

// embeds holds a map through an unexported embedded struct, whose exported fields msgpack encodes
// inline.
type embeds struct{ inner }

type inner struct{ Value any }

type typedPayload struct{ Data typedTwin }

func (typedPayload) Name() string { return "typed_payload" }

func fill[M ~map[K]V, K comparable, V any](m M, entry func(i int) (K, V)) M {
	for i := range 32 {
		k, v := entry(i)
		m[k] = v
	}

	return m
}

func TestSerializeEncodesMapsBehindInterfacesInStableOrder(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		data func() any
	}{
		{"map in any", func() any {
			return fill(heldScores{}, func(i int) (string, int) { return strconv.Itoa(i), i })
		}},
		{"unnamed map in any", func() any {
			// No test declares map[uint16]string, so nothing else registers it.
			return fill(map[uint16]string{}, func(i int) (uint16, string) { return uint16(i), strconv.Itoa(i) })
		}},
		{"array of maps in any", func() any {
			return [2]any{
				fill(arrayScores{}, func(i int) (string, uint8) { return strconv.Itoa(i), uint8(i) }),
				fill(arrayScores{}, func(i int) (string, uint8) { return "x" + strconv.Itoa(i), uint8(i) }),
			}
		}},
		{"map with a pointer key holding a map", func() any {
			scores := fill(keyScores{}, func(i int) (string, float64) { return strconv.Itoa(i), float64(i) })
			return map[*heldByKey]int{{Value: scores}: 1}
		}},
		{"two slices of one array, the longer second", func() any {
			list := []any{
				fill(headScores{}, func(i int) (int8, string) { return int8(i), strconv.Itoa(i) }),
				fill(tailScores{}, func(i int) (int16, string) { return int16(i), strconv.Itoa(i) }),
			}

			return []any{list[:1], list}
		}},
		{"pointer to an immutable slice of any holding maps", func() any {
			s := immutable.SliceOf[any](
				fill(pointedFrozen{}, func(i int) (string, uint16) { return strconv.Itoa(i), uint16(i) }),
			)

			return &s
		}},
		{"struct with a pointer to an immutable map of any holding maps", func() any {
			var m immutable.Map[string, any]
			m.Set("k", fill(pointedTable{}, func(i int) (uint32, string) { return uint32(i), strconv.Itoa(i) }))

			return immutablePointer{Table: &m}
		}},
		{"pointers to a struct and to its first field", func() any {
			// The walk must tell the two apart by type to reach Second.
			o := &sharesAddress{
				Second: fill(secondScores{}, func(i int) (uint64, string) { return uint64(i), strconv.Itoa(i) }),
			}

			return []any{&o.First, o}
		}},
		{"embedded struct holding a map in any", func() any {
			scores := fill(inlineScores{}, func(i int) (uint8, string) { return uint8(i), strconv.Itoa(i) })
			return embeds{inner{Value: scores}}
		}},
		{"slice of maps in any", func() any {
			list := make([]any, 3)
			for n := range list {
				list[n] = fill(listedScores{}, func(i int) (string, int16) { return strconv.Itoa(i), int16(n * i) })
			}

			return list
		}},
		{"map of any holding maps", func() any {
			return fill(tableOfAny{}, func(i int) (string, any) {
				return strconv.Itoa(i), fill(tableScores{}, func(j int) (string, uint32) {
					return strconv.Itoa(j), uint32(i * j)
				})
			})
		}},
		{"pointer to a struct holding a map in any", func() any {
			return &heldByPointer{Value: fill(pointedScores{}, func(i int) (int64, string) {
				return int64(i - 16), strconv.Itoa(i)
			})}
		}},
		{"immutable slice of any holding maps", func() any {
			return immutable.SliceOf[any](
				fill(frozenScores{}, func(i int) (string, int8) { return strconv.Itoa(i), int8(i) }),
				fill(frozenScores{}, func(i int) (string, int8) { return "x" + strconv.Itoa(i), int8(-i) }),
			)
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			p := dynamicPayload{Data: tt.data()}

			first, err := schema.Serialize(p)
			require.NoError(t, err)

			for range 50 {
				again, err := schema.Serialize(p)
				require.NoError(t, err)
				require.Equal(t, first, again, "equal maps behind an interface must encode to equal bytes")
			}
		})
	}
}

// A map behind an interface must encode to the same bytes as the same map in a typed field.
func TestSerializeEncodesMapsBehindInterfacesLikeTypedMaps(t *testing.T) {
	t.Parallel()

	scores := fill(anyTwin{}, func(i int) (string, int64) { return strconv.Itoa(i), int64(i) })

	// The typed payload declares typedTwin, not anyTwin, so it cannot register the type held behind
	// the interface.
	dynamic, err := schema.Serialize(dynamicPayload{Data: scores})
	require.NoError(t, err)

	typed, err := schema.Serialize(typedPayload{Data: typedTwin(scores)})
	require.NoError(t, err)

	assert.Equal(t, typed, dynamic)
}

func TestSerializeRegistersMapsBehindInterfacesConcurrently(t *testing.T) {
	t.Parallel()

	p := dynamicPayload{Data: fill(parallelScore{}, func(i int) (string, int) { return strconv.Itoa(i), i })}

	const workers = 16

	results := make([][][]byte, workers)
	errs := make([]error, workers)

	var wg sync.WaitGroup
	for n := range workers {
		wg.Go(func() {
			for range 20 {
				data, err := schema.Serialize(p)
				if err != nil {
					errs[n] = err
					return
				}

				results[n] = append(results[n], data)
			}
		})
	}

	wg.Wait()
	require.NoError(t, errors.Join(errs...))

	for _, worker := range results {
		for _, data := range worker {
			require.Equal(t, results[0][0], data, "concurrent first encodes must agree")
		}
	}
}

func TestSerializeEncodesNilPayload(t *testing.T) {
	t.Parallel()

	data, err := schema.Serialize(nil)
	require.NoError(t, err)
	assert.Equal(t, []byte{0xc0}, data) // MessagePack nil
}

// The types below encode themselves, so msgpack calls their method and never reads their fields.
// The walk must not read them either: each holds a cycle a walk of its fields would follow forever.
type (
	selfLoop struct {
		Self  *selfLoop
		Value any
	}

	hidesCycles struct {
		Items []any
		Table map[string]any
	}

	graph     struct{ Root *graphNode }
	graphNode struct {
		A, B *graphNode
		Data any
	}
)

func (*selfLoop) EncodeMsgpack(e *msgpack.Encoder) error    { return e.EncodeString("self loop") }
func (*hidesCycles) EncodeMsgpack(e *msgpack.Encoder) error { return e.EncodeString("hides cycles") }
func (graph) EncodeMsgpack(e *msgpack.Encoder) error        { return e.EncodeString("graph") }

func TestSerializeSkipsTypesThatEncodeThemselves(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		data func() any
		want string
	}{
		{"pointer to itself", func() any {
			l := &selfLoop{Value: map[string]int{"a": 1}}
			l.Self = l

			return l
		}, "self loop"},
		{"slice and map containing themselves", func() any {
			h := &hidesCycles{Items: make([]any, 1), Table: map[string]any{}}
			h.Items[0] = h.Items
			h.Table["self"] = h.Table

			return h
		}, "hides cycles"},
		{"graph node pointing to itself twice", func() any {
			n := &graphNode{Data: 1}
			n.A, n.B = n, n

			return graph{Root: n}
		}, "graph"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			data, err := schema.Serialize(dynamicPayload{Data: tt.data()})
			require.NoError(t, err)
			assert.Contains(t, string(data), tt.want)
		})
	}
}

// lockedRegistry encodes itself under its own lock and never encodes Items.
type lockedRegistry struct {
	mu    sync.Mutex
	Items map[string]any
}

func (r *lockedRegistry) EncodeMsgpack(e *msgpack.Encoder) error {
	r.mu.Lock()
	defer r.mu.Unlock()

	return e.EncodeInt(int64(len(r.Items)))
}

func (r *lockedRegistry) set(i int) {
	r.mu.Lock()
	defer r.mu.Unlock()

	r.Items[strconv.Itoa(i%64)] = i
}

// Serialize must not read Items, even though it is exported: msgpack only calls EncodeMsgpack.
// Iterating Items while set writes it is a fatal concurrent map access.
func TestSerializeSkipsFieldsOfTypesThatEncodeThemselves(t *testing.T) {
	t.Parallel()

	r := &lockedRegistry{Items: map[string]any{}}
	serializeWhileWriting(t, dynamicPayload{Data: r}, r.set)
}

// serializeWhileWriting serializes p repeatedly while another goroutine calls write.
func serializeWhileWriting(t *testing.T, p schema.Serializable, write func(i int)) {
	t.Helper()

	for i := range 64 {
		write(i)
	}

	stop := make(chan struct{})

	var wg sync.WaitGroup
	wg.Go(func() {
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			default:
				write(i)
			}
		}
	})

	defer wg.Wait()
	defer close(stop)

	for range 20000 {
		_, err := schema.Serialize(p)
		require.NoError(t, err)
	}
}

func TestSerializeEncodesNilInterfaceField(t *testing.T) {
	t.Parallel()

	data, err := schema.Serialize(dynamicPayload{})
	require.NoError(t, err)

	var got dynamicPayload
	require.NoError(t, schema.Deserialize(data, &got))
	assert.Nil(t, got.Data)
}

// guardedCache keeps state msgpack never encodes, guarded by its own lock.
type guardedCache struct {
	mu      sync.Mutex
	items   map[string]any
	Skipped map[string]any `msgpack:"-"`
	Label   string
}

func (c *guardedCache) set(i int) {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.items[strconv.Itoa(i%64)] = i
	c.Skipped[strconv.Itoa(i%64)] = i
}

// Serialize must read only what msgpack encodes. Iterating items or Skipped while set writes them
// is a fatal concurrent map access that recover cannot catch.
func TestSerializeSkipsFieldsMsgpackDoesNotEncode(t *testing.T) {
	t.Parallel()

	c := &guardedCache{items: map[string]any{}, Skipped: map[string]any{}, Label: "cache"}
	serializeWhileWriting(t, dynamicPayload{Data: c}, c.set)
}

type benchElem struct {
	A, B, C, D int
	V          any
}

type benchElems struct{ Items []benchElem }

func (benchElems) Name() string { return "bench_elems" }

func BenchmarkSerialize(b *testing.B) {
	elems := benchElems{Items: make([]benchElem, 100)}
	for i := range elems.Items {
		elems.Items[i] = benchElem{A: i, B: i, C: i, D: i, V: i}
	}

	ints := make([]any, 100)
	for i := range ints {
		ints[i] = i
	}

	benches := []struct {
		name    string
		payload schema.Serializable
	}{
		{"no interface", payload{ID: 1, Ints: []int{1, 2, 3}, Metadata: map[string]int{"a": 1, "b": 2}}},
		{"100 structs with an any", elems},
		{"any holding 100 ints", dynamicPayload{Data: ints}},
		{"any holding a map", dynamicPayload{Data: map[string]int{"a": 1, "b": 2, "c": 3}}},
	}
	for _, bb := range benches {
		b.Run(bb.name, func(b *testing.B) {
			b.ReportAllocs()

			for b.Loop() {
				if _, err := schema.Serialize(bb.payload); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

// Each node below points to itself next to an interface, in a place msgpack never reads: the walk
// must end there instead of following the cycle.
type (
	registeredNode struct {
		Next *registeredNode
		Data any
	}

	zeroNode struct {
		Next *zeroNode
		Data any
	}

	omitsZeroNode struct {
		Node *zeroNode `msgpack:",omitempty"`
	}

	shadowedNode struct {
		Next *shadowedNode
		Data any
	}

	// shadowsLoop lists Loop first: msgpack keeps the first field of a name it meets, so the inline
	// hasLoop.Loop is the one it drops.
	shadowsLoop struct {
		Loop    int
		hasLoop `msgpack:",inline"` //nolint:embeddedstructfieldcheck // Must follow Loop, see above.
	}

	hasLoop struct{ Loop *shadowedNode }
)

func (*zeroNode) IsZero() bool { return true }

func (omitsZeroNode) Name() string { return "omits_zero_node" }

func (shadowsLoop) Name() string { return "shadows_loop" }

func TestSerializeEndsWalkOfCyclesMsgpackSkips(t *testing.T) {
	t.Parallel()

	msgpack.Register(registeredNode{}, func(e *msgpack.Encoder, _ reflect.Value) error {
		return e.EncodeString("registered")
	}, nil)

	registered := &registeredNode{Data: 1}
	registered.Next = registered

	// A chain of 16 nodes whose last points to itself: the cycle begins after the walk has recorded
	// more visits than it keeps without a map.
	chain := make([]*registeredNode, 16)
	for i := range chain {
		chain[i] = &registeredNode{Data: i}
		if i > 0 {
			chain[i-1].Next = chain[i]
		}
	}

	chain[len(chain)-1].Next = chain[len(chain)-1]

	zero := &zeroNode{Data: 1}
	zero.Next = zero

	shadowed := &shadowedNode{Data: 1}
	shadowed.Next = shadowed

	tests := []struct {
		name    string
		payload schema.Serializable
	}{
		{"type with a registered encoder", dynamicPayload{Data: registered}},
		{"long chain ending in a cycle", dynamicPayload{Data: chain[0]}},
		{"omitempty field whose IsZero is true", omitsZeroNode{Node: zero}},
		{"field shadowed by an inline embed", shadowsLoop{Loop: 3, hasLoop: hasLoop{Loop: shadowed}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			want, err := msgpack.Marshal(tt.payload)
			require.NoError(t, err)

			got, err := schema.Serialize(tt.payload)
			require.NoError(t, err)
			assert.Equal(t, want, got)
		})
	}
}
