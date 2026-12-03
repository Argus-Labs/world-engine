package cardinal

import (
	"fmt"
	"math/rand/v2"
	"net/netip"
	"reflect"
	"sync"
	"testing"
	"time"
	"unsafe"

	"github.com/argus-labs/world-engine/pkg/immutable"
	"github.com/argus-labs/world-engine/pkg/testutils"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/vmihailenco/msgpack/v5"
	"google.golang.org/protobuf/proto"
)

func TestComponent_RegisterModelFuzz(t *testing.T) {
	t.Parallel()
	prng := testutils.NewRand(t)

	const (
		opsMax     = 1 << 15
		opRegister = "register"
		opGetID    = "getID"
	)

	operations := []string{opRegister, opGetID}
	weights := testutils.RandOpWeights(prng, operations)

	impl := newComponentManager()
	model := make(map[string]componentID)

	for range opsMax {
		switch testutils.RandWeightedOp(prng, weights) {
		case opRegister:
			name := randValidComponentName(prng)

			implID, created, implErr := impl.register[testutils.SimpleComponent](name)
			modelID, modelExists := model[name]

			require.NoError(t, implErr)

			if modelExists {
				assert.False(t, created)
				assert.Equal(t, modelID, implID, "re-register(%s) ID mismatch", name)
			} else {
				assert.True(t, created)

				model[name] = implID
			}

		case opGetID:
			var name string
			if len(model) > 0 && prng.Float64() < 0.8 {
				name = testutils.RandMapKey(prng, model)
			} else {
				name = randValidComponentName(prng)
			}

			implID, implErr := impl.getID(name)
			modelID, modelExists := model[name]

			assert.Equal(t, modelExists, implErr == nil, "getID(%s) existence mismatch", name)

			if modelExists {
				assert.Equal(t, modelID, implID, "getID(%s) ID mismatch", name)
			}

		default:
			panic("unreachable")
		}
	}

	seenIDs := make(map[componentID]string)
	for name, id := range impl.catalog {
		if prevName, seen := seenIDs[id]; seen {
			t.Errorf("ID %d is mapped by both %q and %q", id, prevName, name)
		}

		seenIDs[id] = name
		assert.Less(t, id, impl.nextID, "ID for %q is out of range", name)
	}

	assert.Len(t, impl.catalog, len(model), "catalog length mismatch")

	for name, modelID := range model {
		implID, err := impl.getID(name)
		require.NoError(t, err, "component %q in model but not in impl", name)
		assert.Equal(t, modelID, implID, "component %q ID mismatch", name)
	}
}

func TestComponent_NameValidationFuzz(t *testing.T) {
	t.Parallel()
	prng := testutils.NewRand(t)

	const opsMax = 1 << 15

	valid, invalid := 0, 0

	for range opsMax {
		b := []byte(randValidComponentName(prng))

		if prng.Float64() < 0.95 && len(b) > 0 {
			numFlips := prng.IntN(5) + 1
			for range numFlips {
				idx := prng.IntN(len(b))
				bit := uint8(1 << prng.IntN(8))
				b[idx] ^= bit
			}
		}

		name := string(b)
		expected := assertNameProperties(name)
		actual := validateComponentName(name) == nil
		assert.Equal(t, expected, actual, "mismatch for name: %q", name)

		if actual {
			valid++
		} else {
			invalid++
		}
	}

	assert.Equal(t, opsMax, valid+invalid)
}

func assertNameProperties(name string) bool {
	if name == "" {
		return false
	}

	first := name[0]
	if (first < 'a' || first > 'z') && (first < 'A' || first > 'Z') && first != '_' {
		return false
	}

	for i := 1; i < len(name); i++ {
		c := name[i]
		if (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') && (c < '0' || c > '9') && c != '_' {
			return false
		}
	}

	return true
}

func randValidComponentName(prng *rand.Rand) string {
	const (
		firstChars = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ_"
		restChars  = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789_"
	)

	length := prng.IntN(100) + 1
	b := make([]byte, length)

	b[0] = firstChars[prng.IntN(len(firstChars))]
	for i := 1; i < length; i++ {
		b[i] = restChars[prng.IntN(len(restChars))]
	}

	return string(b)
}

type conflictingComponent struct {
	testutils.SimpleComponent
}

type implicitNameComp struct {
	HP int
}

type pointerNameComp struct {
	HP int
}

func (*pointerNameComp) Name() string { return "pointer_name_comp" }

func TestWorld_RegisterComponentOptionalNameAndSafety(t *testing.T) {
	t.Parallel()

	w := newBareWorld()

	// Component without Name() uses its Go type name automatically.
	hpStore, err := w.tryRegisterComponent[implicitNameComp]()
	require.NoError(t, err)
	assert.Equal(t, "implicitNameComp", hpStore.Name())

	// Pointer types and pointer-receiver Name() are rejected at registration.
	_, err = w.tryRegisterComponent[*implicitNameComp]()
	require.ErrorContains(t, err, "pointer type")

	_, err = w.tryRegisterComponent[pointerNameComp]()
	require.ErrorContains(t, err, "pointer receiver")

	_, err = w.tryRegisterComponent[struct{ X int }]()
	require.ErrorContains(t, err, "anonymous type")
}

func TestWorld_RegisterComponentRejectsNameCollision(t *testing.T) {
	t.Parallel()

	w := newBareWorld()
	store, err := w.tryRegisterComponent[testutils.SimpleComponent]()
	require.NoError(t, err)

	eid := w.Create()
	_, err = store.Set(eid, testutils.SimpleComponent{Value: 42})
	require.NoError(t, err)

	storeDup, err := w.tryRegisterComponent[testutils.SimpleComponent]()
	require.NoError(t, err)
	require.Same(t, store, storeDup)

	_, err = w.tryRegisterComponent[conflictingComponent]()
	require.ErrorContains(t, err, "component simple_component already registered with a different type")

	_, err = w.tryLookupComponent[conflictingComponent]()
	require.ErrorIs(t, err, errComponentNotFound)

	got, ok := store.Get(eid)
	require.True(t, ok)
	require.Equal(t, testutils.SimpleComponent{Value: 42}, *got)
}

// -------------------------------------------------------------------------------------------------
// Component type validation
// -------------------------------------------------------------------------------------------------

type valuePoint struct{ X, Y int }

type sliceHolder struct{ Items []int }

type hiddenOnly struct {
	n int //nolint:unused // Only its type is inspected.
}

type hiddenBesideExported struct {
	X     int
	items []int //nolint:unused // Only its type is inspected.
}

type hiddenBesideSkipped struct {
	X     int
	cache []int `msgpack:"-"` //nolint:unused // Only its type is inspected.
}

type cooldownComponent struct {
	X        int
	cooldown int //nolint:unused // Only its type is inspected.
}

type chanHolder struct{ C chan int }

type selfViaImmutable struct {
	Children immutable.Slice[selfViaImmutable]
}

type selfViaMap struct {
	Kids immutable.Map[int, selfViaMap]
}

type playerKey uint64

type mapsComponent struct {
	Memory  immutable.Map[playerKey, valuePoint]
	Nested  immutable.Map[string, immutable.Map[int8, int]]
	Lists   immutable.Map[uint32, immutable.Slice[string]]
	History immutable.Slice[immutable.Map[string, int]]
}

func (mapsComponent) Name() string { return "maps_component" }

type plainCollectionsComponent struct {
	Items   []valuePoint
	Scores  map[string]int
	ByID    map[playerKey][]string
	OptNote *string
}

func (plainCollectionsComponent) Name() string { return "plain_collections" }

type fixedPoint struct{ raw int64 } //nolint:recvcheck // msgpack encodes a copy, decodes a pointer.

func (f fixedPoint) EncodeMsgpack(e *msgpack.Encoder) error { return e.EncodeInt(f.raw) }

func (f *fixedPoint) DecodeMsgpack(d *msgpack.Decoder) error {
	raw, err := d.DecodeInt64()
	f.raw = raw

	return err
}

type pointerEncoder struct{ raw int64 }

func (p *pointerEncoder) EncodeMsgpack(e *msgpack.Encoder) error { return e.EncodeInt(p.raw) }

func (p *pointerEncoder) DecodeMsgpack(d *msgpack.Decoder) error {
	raw, err := d.DecodeInt64()
	p.raw = raw

	return err
}

type encodeOnly struct{ raw int64 }

func (e encodeOnly) EncodeMsgpack(enc *msgpack.Encoder) error { return enc.EncodeInt(e.raw) }

type codecWithSlice struct{ items []int } //nolint:recvcheck // msgpack encodes a copy, decodes a pointer.

func (c codecWithSlice) EncodeMsgpack(e *msgpack.Encoder) error { return e.Encode(c.items) }

func (c *codecWithSlice) DecodeMsgpack(d *msgpack.Decoder) error { return d.Decode(&c.items) }

type counter int

type pair [2]int

type Counter int

type embeddedFixedPoint struct {
	fixedPoint

	Score int
}

type wrapperWithTime struct {
	time.Time

	Y int
}

type hiddenBesideTagged struct {
	n int    //nolint:unused // Only its type is inspected.
	D string `msgpack:"-"`
}

type taggedOnly struct {
	Debug string `msgpack:"-"`
}

type buff struct { //nolint:recvcheck // msgpack encodes a copy, decodes a pointer.
	time.Time

	Stacks int
}

func (buff) Name() string { return "buff" }

func (b buff) EncodeMsgpack(e *msgpack.Encoder) error {
	if err := e.EncodeArrayLen(2); err != nil {
		return err
	}

	if err := e.EncodeInt(b.UnixNano()); err != nil {
		return err
	}

	return e.EncodeInt(int64(b.Stacks))
}

func (b *buff) DecodeMsgpack(d *msgpack.Decoder) error {
	if _, err := d.DecodeArrayLen(); err != nil {
		return err
	}

	nanos, err := d.DecodeInt64()
	if err != nil {
		return err
	}

	b.Time = time.Unix(0, nanos).UTC()
	b.Stacks, err = d.DecodeInt()

	return err
}

type buffByPointer struct {
	time.Time

	Stacks int
}

func (b *buffByPointer) EncodeMsgpack(e *msgpack.Encoder) error { return e.EncodeInt(int64(b.Stacks)) }

func (b *buffByPointer) DecodeMsgpack(d *msgpack.Decoder) error {
	stacks, err := d.DecodeInt()
	b.Stacks = stacks

	return err
}

type sliceWithOwnCodec struct { //nolint:recvcheck // msgpack encodes a copy, decodes a pointer.
	immutable.Slice[int]

	N int
}

func (s sliceWithOwnCodec) EncodeMsgpack(e *msgpack.Encoder) error { return e.EncodeInt(int64(s.N)) }

func (s *sliceWithOwnCodec) DecodeMsgpack(d *msgpack.Decoder) error {
	n, err := d.DecodeInt()
	s.N = n

	return err
}

type codecComponent struct {
	Speed fixedPoint
	Peer  netip.Addr
}

func (codecComponent) Name() string { return "codec_component" }

type badChannelComponent struct{ C chan int }

func (badChannelComponent) Name() string { return "bad_channel" }

func TestComponent_ValidateTypeAllowsStorableShapes(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		typ  reflect.Type
	}{
		{"scalars", reflect.TypeFor[struct {
			B bool
			I int64
			U uint8
			F float32
		}]()},
		{"string", reflect.TypeFor[struct{ S string }]()},
		{"fixed array", reflect.TypeFor[struct{ A [4]int }]()},
		{"plain Go slice", reflect.TypeFor[sliceHolder]()},
		{"plain Go byte slice", reflect.TypeFor[struct{ B []byte }]()},
		{"plain Go map with string key", reflect.TypeFor[struct{ Scores map[string]int }]()},
		{"plain Go map with int key", reflect.TypeFor[struct{ ByID map[playerKey][]valuePoint }]()},
		{"plain Go pointer", reflect.TypeFor[struct{ P *valuePoint }]()},
		{"codec holding a slice", reflect.TypeFor[struct{ C codecWithSlice }]()},
		{"time.Time", reflect.TypeFor[struct{ T time.Time }]()},
		{"immutable.Slice of scalars", reflect.TypeFor[struct{ S immutable.Slice[int] }]()},
		{"immutable.Slice of structs", reflect.TypeFor[struct{ S immutable.Slice[valuePoint] }]()},
		{"type reaching itself through immutable.Slice", reflect.TypeFor[selfViaImmutable]()},
		{"type reaching itself through immutable.Map", reflect.TypeFor[selfViaMap]()},
		{"immutable.Map shapes", reflect.TypeFor[mapsComponent]()},
		{"unexported field skipped by its tag", reflect.TypeFor[hiddenBesideSkipped]()},
		{"blank padding field", reflect.TypeFor[struct {
			X int
			_ [4]byte
		}]()},
		{"empty struct", reflect.TypeFor[struct{ E struct{} }]()},
		{"type with its own codec", reflect.TypeFor[struct{ F fixedPoint }]()},
		{"netip types", reflect.TypeFor[struct {
			A  netip.Addr
			AP netip.AddrPort
			P  netip.Prefix
		}]()},
		{"embedded codec type under the struct's own codec", reflect.TypeFor[buff]()},
		{"struct whose fields are all skipped by their tag", reflect.TypeFor[taggedOnly]()},
		{"embedded unexported struct", reflect.TypeFor[struct {
			valuePoint

			Z int
		}]()},
		{"embedded exported number", reflect.TypeFor[struct {
			Counter

			Z int
		}]()},
		{"field skipped by its tag", reflect.TypeFor[struct {
			X     int
			OnHit func() `msgpack:"-"`
		}]()},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			assert.NoError(t, validateComponentType(tc.typ))
		})
	}
}

func TestComponent_ValidateTypeRefusesUnstorableFields(t *testing.T) {
	t.Parallel()

	const (
		iface       = "is an interface"
		mapKey      = "map key must be a string or integer"
		notData     = "is not data"
		unsupported = "cannot be encoded in a snapshot"
		pointerOnly = "has its encoding method only on a pointer"
		oneSided    = "encodes or decodes itself but not both"
		embedded    = "is embedded, so its own codec stores the whole struct"
		unexported  = "is embedded with an unexported type"
		hidden      = "is unexported, so a snapshot drops it"
	)

	cases := []struct {
		name string
		typ  reflect.Type
		want []string
	}{
		{"empty interface", reflect.TypeFor[struct{ V any }](), []string{".V (interface {}) " + iface}},
		{"float map key", reflect.TypeFor[struct{ M map[float64]int }](), []string{".M (map[float64]int) " + mapKey}},
		{"struct map key", reflect.TypeFor[struct{ M map[valuePoint]int }](),
			[]string{".M (map[cardinal.valuePoint]int) " + mapKey}},
		{"channel", reflect.TypeFor[struct{ C chan int }](), []string{".C (chan int) " + notData}},
		{"function", reflect.TypeFor[struct{ F func() }](), []string{".F (func()) " + notData}},
		{"unsafe.Pointer", reflect.TypeFor[struct{ P unsafe.Pointer }](), []string{".P (unsafe.Pointer) " + notData}},
		{"method interface", reflect.TypeFor[struct{ S fmt.Stringer }](), []string{".S (fmt.Stringer) " + notData}},
		{"struct with no exported fields", reflect.TypeFor[struct{ H hiddenOnly }](),
			[]string{".H (cardinal.hiddenOnly) " + notData}},
		{"sync.Mutex", reflect.TypeFor[struct{ M sync.Mutex }](), []string{".M (sync.Mutex) " + notData}},
		{"slice of channels", reflect.TypeFor[struct{ C []chan int }](), []string{".C[] (chan int) " + notData}},
		{"map of functions", reflect.TypeFor[struct{ M map[string]func() }](),
			[]string{".M{value} (func()) " + notData}},
		{"pointer to chanHolder", reflect.TypeFor[struct{ P *chanHolder }](), []string{".P.C (chan int) " + notData}},
		{"uintptr", reflect.TypeFor[struct{ U uintptr }](), []string{".U (uintptr) " + unsupported}},
		{"complex64", reflect.TypeFor[struct{ C complex64 }](), []string{".C (complex64) " + unsupported}},
		{"complex128", reflect.TypeFor[struct{ C complex128 }](), []string{".C (complex128) " + unsupported}},
		{"encoder with a pointer receiver", reflect.TypeFor[struct{ P pointerEncoder }](),
			[]string{".P (cardinal.pointerEncoder) " + pointerOnly}},
		{"encoder without a decoder", reflect.TypeFor[struct{ E encodeOnly }](),
			[]string{".E (cardinal.encodeOnly) " + oneSided}},
		{"embedded codec type beside another field", reflect.TypeFor[embeddedFixedPoint](),
			[]string{"embeddedFixedPoint.fixedPoint (cardinal.fixedPoint) " + embedded}},
		{"embedded time.Time beside another field", reflect.TypeFor[struct {
			time.Time

			Score int
		}](), []string{".Time (time.Time) " + embedded}},
		{"codec promoted through embedded struct", reflect.TypeFor[struct{ wrapperWithTime }](),
			[]string{".wrapperWithTime (cardinal.wrapperWithTime) " + embedded}},
		{"unexported field beside a tag-skipped one", reflect.TypeFor[struct{ H hiddenBesideTagged }](),
			[]string{".H (cardinal.hiddenBesideTagged) " + notData}},
		{"embedded codec type when encoder has pointer receiver", reflect.TypeFor[buffByPointer](),
			[]string{"buffByPointer.Time (time.Time) " + embedded}},
		{"embedded codec type with the same method", reflect.TypeFor[sliceWithOwnCodec](),
			[]string{"sliceWithOwnCodec.Slice (immutable.Slice[int]) " + embedded}},
		{"unexported field beside exported ones", reflect.TypeFor[hiddenBesideExported](),
			[]string{"hiddenBesideExported.items ([]int) " + hidden}},
		{"unexported field in a nested struct", reflect.TypeFor[struct{ In hiddenBesideExported }](),
			[]string{".In.items ([]int) " + hidden}},
		{"unexported field in an embedded struct", reflect.TypeFor[struct {
			hiddenBesideExported

			Z int
		}](), []string{".hiddenBesideExported.items ([]int) " + hidden}},
		{"unexported field behind a slice, map and pointer", reflect.TypeFor[struct {
			L []hiddenBesideExported
			M map[string]hiddenBesideExported
			P *hiddenBesideExported
		}](), []string{".L[].items ([]int) " + hidden, ".M{value}.items ([]int) " + hidden, ".P.items ([]int) " + hidden}},
		{"embedded unexported number", reflect.TypeFor[struct {
			counter

			Z int
		}](), []string{".counter (cardinal.counter) " + unexported}},
		{"embedded unexported array", reflect.TypeFor[struct {
			pair

			Z int
		}](), []string{".pair (cardinal.pair) " + unexported}},
		{"every offending field is reported", reflect.TypeFor[struct {
			A any
			B int
			C chan int
			D complex64
		}](), []string{".A (interface {}) " + iface, ".C (chan int) " + notData, ".D (complex64) " + unsupported}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			err := validateComponentType(tc.typ)
			require.Error(t, err)
			joined, ok := err.(interface{ Unwrap() []error })
			require.True(t, ok, "errors are joined, one per field")

			errs := joined.Unwrap()
			require.Len(t, errs, len(tc.want), "got: %v", err)

			for i, want := range tc.want {
				assert.Contains(t, errs[i].Error(), want)
			}
		})
	}
}

func TestWorld_RegisterComponentRejectsUnstorableFields(t *testing.T) {
	t.Parallel()

	w := newBareWorld()

	_, err := w.tryRegisterComponent[badChannelComponent]()
	require.ErrorContains(t, err, "component bad_channel")
	require.ErrorContains(t, err, "badChannelComponent.C (chan int)")

	_, lookupErr := w.state.components.getID("bad_channel")
	require.ErrorIs(t, lookupErr, errComponentNotFound)

	store, err := w.tryRegisterComponent[testutils.SimpleComponent]()
	require.NoError(t, err)
	assert.Equal(t, componentID(0), store.componentID())
}

func TestWorld_RegisterComponentRejectsUnexportedFields(t *testing.T) {
	t.Parallel()

	w := newBareWorld()

	_, err := w.tryRegisterComponent[cooldownComponent]()
	require.ErrorContains(t, err, "cooldownComponent.cooldown (int) is unexported, so a snapshot drops it")
}

func TestWorldState_PlainGoCollectionsRoundTripThroughSnapshot(t *testing.T) {
	t.Parallel()

	w := newBareWorld()
	store, err := w.tryRegisterComponent[plainCollectionsComponent]()
	require.NoError(t, err)

	e := w.Create()
	note := "hello"
	ptr, err := store.Set(e, plainCollectionsComponent{
		Items:   []valuePoint{{X: 1, Y: 2}, {X: 3, Y: 4}},
		Scores:  map[string]int{"bob": 10, "alice": 20},
		ByID:    map[playerKey][]string{9: {"a", "b"}, 2: {"c"}},
		OptNote: &note,
	})
	require.NoError(t, err)

	// Direct in-place mutation without Set.
	ptr.Items = append(ptr.Items, valuePoint{X: 5, Y: 6})
	ptr.Scores["charlie"] = 30

	pb, err := w.state.toProto()
	require.NoError(t, err)

	restored := newBareWorld()
	rStore, err := restored.tryRegisterComponent[plainCollectionsComponent]()
	require.NoError(t, err)
	require.NoError(t, restored.state.fromProto(pb))

	got, ok := rStore.Get(e)
	require.True(t, ok)
	assert.Equal(t, *ptr, *got)

	// Re-encoding after restore must produce identical bytes (deterministic map order).
	again, err := restored.state.toProto()
	require.NoError(t, err)
	assert.True(t, proto.Equal(pb, again))
}

func TestWorldState_CodecTypesRoundTripThroughSnapshot(t *testing.T) {
	t.Parallel()

	w := newBareWorld()
	store, err := w.tryRegisterComponent[codecComponent]()
	require.NoError(t, err)

	e := w.Create()
	value := codecComponent{Speed: fixedPoint{raw: -1234}, Peer: netip.MustParseAddr("2001:db8::1")}
	_, err = store.Set(e, value)
	require.NoError(t, err)

	pb, err := w.state.toProto()
	require.NoError(t, err)

	restored := newBareWorld()
	rStore, err := restored.tryRegisterComponent[codecComponent]()
	require.NoError(t, err)
	require.NoError(t, restored.state.fromProto(pb))

	got, ok := rStore.Get(e)
	require.True(t, ok)
	assert.Equal(t, value, *got)
}

func TestWorldState_MapsRoundTripThroughSnapshot(t *testing.T) {
	t.Parallel()

	w := newBareWorld()
	store, err := w.tryRegisterComponent[mapsComponent]()
	require.NoError(t, err)

	e := w.Create()

	var value mapsComponent
	value.Memory.Set(9, valuePoint{X: 1})
	value.Memory.Set(2, valuePoint{Y: 3})

	var inner immutable.Map[int8, int]
	inner.Set(-1, 1)
	value.Nested.Set("b", inner)
	value.Nested.Set("a", immutable.Map[int8, int]{})
	value.Lists.Set(1, immutable.SliceOf("x", "y"))

	var history immutable.Map[string, int]
	history.Set("k", 4)
	value.History = immutable.SliceOf(history)
	_, err = store.Set(e, value)
	require.NoError(t, err)

	pb, err := w.state.toProto()
	require.NoError(t, err)

	restored := newBareWorld()
	rStore, err := restored.tryRegisterComponent[mapsComponent]()
	require.NoError(t, err)
	require.NoError(t, restored.state.fromProto(pb))

	got, ok := rStore.Get(e)
	require.True(t, ok)
	assert.Equal(t, value, *got)

	again, err := restored.state.toProto()
	require.NoError(t, err)
	assert.True(t, proto.Equal(pb, again))
}

func TestWorldState_OwnCodecOverEmbeddedCodecRoundTripsThroughSnapshot(t *testing.T) {
	t.Parallel()

	w := newBareWorld()
	store, err := w.tryRegisterComponent[buff]()
	require.NoError(t, err)

	e := w.Create()
	value := buff{Time: time.Unix(1_700_000_000, 0).UTC(), Stacks: 7}
	_, err = store.Set(e, value)
	require.NoError(t, err)

	pb, err := w.state.toProto()
	require.NoError(t, err)

	restored := newBareWorld()
	rStore, err := restored.tryRegisterComponent[buff]()
	require.NoError(t, err)
	require.NoError(t, restored.state.fromProto(pb))

	got, ok := rStore.Get(e)
	require.True(t, ok)
	assert.Equal(t, value, *got)
}

type cyclicPtrNode struct {
	V    int
	Next *cyclicPtrNode
}

type cyclicMutualA struct{ B *cyclicMutualB }

type cyclicMutualB struct{ A *cyclicMutualA }

type cyclicPlainMap struct {
	Kids map[string]cyclicPlainMap
}

type cyclicPlainSlice struct {
	Children []cyclicPlainSlice
}

type nonCyclicDAG struct {
	Left  *aliasPtrVal
	Right *aliasPtrVal
}

func TestSafety_ValidateTypeRejectsMutableCyclesAllowsDAGAndImmutableTrees(t *testing.T) {
	t.Parallel()

	require.ErrorContains(t, validateType(reflect.TypeFor[cyclicPtrNode]()), "recursive type cycle")
	require.ErrorContains(t, validateType(reflect.TypeFor[cyclicMutualA]()), "recursive type cycle")
	require.ErrorContains(t, validateType(reflect.TypeFor[cyclicPlainMap]()), "recursive type cycle")
	require.ErrorContains(t, validateType(reflect.TypeFor[cyclicPlainSlice]()), "recursive type cycle")
	require.NoError(t, validateType(reflect.TypeFor[nonCyclicDAG]()))
	require.NoError(t, validateType(reflect.TypeFor[selfViaImmutable]()))
	require.NoError(t, validateType(reflect.TypeFor[selfViaMap]()))
}
