package snapshot_test

import (
	"bytes"
	"encoding/binary"
	"hash/crc32"
	"io"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/vmihailenco/msgpack/v5"

	"github.com/argus-labs/world-engine/pkg/immutable"
	"github.com/argus-labs/world-engine/world"
	"github.com/argus-labs/world-engine/world/bag"
	"github.com/argus-labs/world-engine/world/physics"
	"github.com/argus-labs/world-engine/world/snapshot"
)

type testCellCoord struct {
	X int32
	Z int32
}

type testMyByte uint8

type testBinaryBlob struct {
	Data string
}

func (b testBinaryBlob) MarshalBinary() ([]byte, error) {
	return []byte("bin:" + b.Data), nil
}

func (b *testBinaryBlob) UnmarshalBinary(raw []byte) error {
	b.Data = strings.TrimPrefix(string(raw), "bin:")
	return nil
}

type testTextCode struct {
	Code string
}

func (c testTextCode) MarshalText() ([]byte, error) {
	return []byte("txt:" + c.Code), nil
}

func (c *testTextCode) UnmarshalText(raw []byte) error {
	c.Code = strings.TrimPrefix(string(raw), "txt:")
	return nil
}

type testEmbeddedBase struct {
	Promoted int
	Shadowed string
}

type TestEmbeddedPtr struct {
	FromPtr int
}

type testNested struct {
	Label      string
	Count      int
	unexported string
}

type testEntity struct {
	Name    string
	HP      float64
	Credits map[world.ID]float64
	Stats   map[string]int
	cache   string
}

type testRichState struct {
	testEmbeddedBase
	*TestEmbeddedPtr

	Shadowed string

	Flag     bool
	I8       int8
	I16      int16
	I32      int32
	I64      int64
	I        int
	U8       uint8
	U16      uint16
	U32      uint32
	U64      uint64
	U        uint
	F32      float32
	F64      float64
	ID       world.ID
	Tick     world.TickNum
	Str      string
	Raw      []byte
	EmptyB   []byte
	NilB     []byte
	NamedB   []testMyByte
	FixedB   [4]byte
	FixedI   [3]int32
	Tags     []string
	EmptyS   []string
	NilS     []string
	Ptr      *testNested
	NilPtr   *testNested
	Nested   testNested
	When     time.Time
	WhenPtr  *time.Time
	NilWhen  *time.Time
	Bin      testBinaryBlob
	Txt      testTextCode
	ImmMap   immutable.Map[string, int]
	ImmSlc   immutable.Slice[int32]
	Renamed  string `msgpack:"custom_name"`
	Omit     string `msgpack:",omitempty"`
	Skipped  string `msgpack:"-"`
	AnyMap   map[string]any
	Entities *world.Map[world.ID, *testEntity]

	ephemeral string
}

func TestWorldMapMsgpackInsertionOrderAndStandaloneCodec(t *testing.T) {
	t.Parallel()

	src := world.NewMap[world.ID, *testEntity](nil)
	src.Set(30, &testEntity{Name: "thirty", HP: 30.5, Stats: map[string]int{"a": 1}})
	src.Set(5, &testEntity{Name: "five", HP: 5.0})
	src.Set(100, &testEntity{Name: "hundred", HP: 100.0})
	src.Set(1, nil)
	src.Set(42, &testEntity{Name: "forty-two", HP: 42.0})

	// Delete two entries without compacting yet; wire bytes must match compacted map.
	require.True(t, src.Delete(5))
	require.True(t, src.Delete(100))

	uncompacted, err := msgpack.Marshal(src)
	require.NoError(t, err)

	src.Compact()

	compacted, err := msgpack.Marshal(src)
	require.NoError(t, err)
	assert.Equal(t, uncompacted, compacted)

	// Decode into a nil *world.Map pointer; order must be preserved and subsequent Set must work.
	var decodedNil *world.Map[world.ID, *testEntity]
	require.NoError(t, msgpack.Unmarshal(compacted, &decodedNil))
	require.NotNil(t, decodedNil)
	assert.Equal(t, []world.ID{30, 1, 42}, mapKeys(decodedNil))

	v30, ok := decodedNil.Get(30)
	require.True(t, ok)
	require.NotNil(t, v30)
	assert.Equal(t, "thirty", v30.Name)
	assert.InDelta(t, 30.5, v30.HP, 0)

	v1, ok := decodedNil.Get(1)
	require.True(t, ok)
	assert.Nil(t, v1)

	decodedNil.Set(99, &testEntity{Name: "added-after-decode"})
	assert.Equal(t, 4, decodedNil.Len())

	// Decode into an already-allocated *world.Map with stale entries; pointer must be preserved.
	prealloc := world.NewMap[world.ID, *testEntity](nil)
	prealloc.Set(777, &testEntity{Name: "stale"})
	origPtr := prealloc

	require.NoError(t, msgpack.Unmarshal(compacted, prealloc))
	assert.Same(t, origPtr, prealloc)
	assert.False(t, prealloc.Has(777))
	assert.Equal(t, []world.ID{30, 1, 42}, mapKeys(prealloc))

	// Empty non-nil map decoded into nil pointer must also be writable.
	empty := world.NewMap[world.ID, int](nil)
	emptyBytes, err := msgpack.Marshal(empty)
	require.NoError(t, err)

	var decodedEmpty *world.Map[world.ID, int]
	require.NoError(t, msgpack.Unmarshal(emptyBytes, &decodedEmpty))
	require.NotNil(t, decodedEmpty)
	assert.Equal(t, 0, decodedEmpty.Len())
	decodedEmpty.Set(7, 70)
	got7, ok := decodedEmpty.Get(7)
	require.True(t, ok)
	assert.Equal(t, 70, got7)
}

func TestEncodeStateDeterminismAcrossRepeatedEncodes(t *testing.T) {
	t.Parallel()

	type detState struct {
		StrInt   map[string]int
		IDFloat  map[world.ID]float64
		IntStr   map[int]string
		BoolStr  map[bool]string
		CellCnt  map[testCellCoord]int
		AnyProps map[string]any
		Entities *world.Map[world.ID, *testEntity]
	}

	build := func(reverse bool) detState {
		s := detState{
			StrInt:   make(map[string]int),
			IDFloat:  make(map[world.ID]float64),
			IntStr:   make(map[int]string),
			BoolStr:  make(map[bool]string),
			CellCnt:  make(map[testCellCoord]int),
			AnyProps: make(map[string]any),
			Entities: world.NewMap[world.ID, *testEntity](nil),
		}

		keys := make([]int, 60)
		for i := range keys {
			keys[i] = i - 30
		}

		entKeys := slices.Clone(keys[:20])
		if reverse {
			slices.Reverse(keys)
			slices.Reverse(entKeys)
		}

		for _, k := range keys {
			name := "k_" + string(rune('a'+(k+30)%26)) + "_" + string(rune('0'+(k+30)%10))
			s.StrInt[name] = k
			s.IDFloat[world.ID(k+100)] = float64(k) * 0.25
			s.IntStr[k] = name
			s.CellCnt[testCellCoord{X: int32(k), Z: int32(-k)}] = k * 3
			s.AnyProps[name] = int64(k)
		}

		if reverse {
			s.BoolStr[true] = "yes"
			s.BoolStr[false] = "no"
		} else {
			s.BoolStr[false] = "no"
			s.BoolStr[true] = "yes"
		}

		// world.Map preserves insertion order, while maps inside its *testEntity values are sorted.
		for _, id := range []world.ID{50, 10, 30} {
			ent := &testEntity{
				Name:    "ent",
				HP:      float64(id),
				Credits: make(map[world.ID]float64),
				Stats:   make(map[string]int),
			}

			for _, k := range entKeys {
				ent.Credits[world.ID(k+1000)] = float64(k)
				ent.Stats["s_"+string(rune('a'+(k+30)%26))] = k
			}

			s.Entities.Set(id, ent)
		}

		return s
	}

	s1 := build(false)
	s2 := build(true)

	var first bytes.Buffer
	require.NoError(t, snapshot.EncodeState(&first, 1, &s1))
	want := first.Bytes()

	// Encoding by value must match encoding by pointer.
	var byVal bytes.Buffer
	require.NoError(t, snapshot.EncodeState(&byVal, 1, s1))
	assert.Equal(t, want, byVal.Bytes())

	// Repeated encodes of both independently constructed instances must be byte-for-byte identical.
	for i := range 30 {
		var b1, b2 bytes.Buffer
		require.NoError(t, snapshot.EncodeState(&b1, 1, &s1))
		require.NoError(t, snapshot.EncodeState(&b2, 1, &s2))
		assert.Equal(t, want, b1.Bytes(), "iteration %d s1", i)
		assert.Equal(t, want, b2.Bytes(), "iteration %d s2", i)
	}
}

func TestEncodeDecodeStateRichGoTypesAndUnexportedPreservation(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 6, 15, 12, 30, 45, 123456000, time.UTC)
	later := now.Add(time.Minute)

	entities := world.NewMap[world.ID, *testEntity](nil)
	entities.Set(20, &testEntity{
		Name:    "beta",
		HP:      75.5,
		Credits: map[world.ID]float64{3: 1.5, 1: 0.5},
		Stats:   map[string]int{"str": 12, "dex": 8},
		cache:   "source-entity-cache",
	})
	entities.Set(5, &testEntity{
		Name: "alpha",
		HP:   100,
	})

	immMap := immutable.MapFrom(func(yield func(string, int) bool) {
		yield("z", 1)
		yield("a", 2)
	})

	src := testRichState{
		testEmbeddedBase: testEmbeddedBase{Promoted: 77, Shadowed: "base-shadowed"},
		TestEmbeddedPtr:  &TestEmbeddedPtr{FromPtr: 88},
		Shadowed:         "outer-wins",
		Flag:             true,
		I8:               -12,
		I16:              -1234,
		I32:              -123456,
		I64:              -9876543210,
		I:                -42,
		U8:               200,
		U16:              50000,
		U32:              3000000000,
		U64:              1234567890123,
		U:                99,
		F32:              3.25,
		F64:              -6.5,
		ID:               world.ID(555),
		Tick:             world.TickNum(4096),
		Str:              "hello world",
		Raw:              []byte{1, 2, 3, 4},
		EmptyB:           []byte{},
		NilB:             nil,
		NamedB:           []testMyByte{9, 8, 7},
		FixedB:           [4]byte{10, 20, 30, 40},
		FixedI:           [3]int32{-1, 0, 1},
		Tags:             []string{"boss", "coop"},
		EmptyS:           []string{},
		NilS:             nil,
		Ptr:              &testNested{Label: "ptr-val", Count: 7, unexported: "src-ptr-secret"},
		NilPtr:           nil,
		Nested:           testNested{Label: "inline", Count: 3, unexported: "src-nested-secret"},
		When:             now,
		WhenPtr:          &later,
		NilWhen:          nil,
		Bin:              testBinaryBlob{Data: "payload"},
		Txt:              testTextCode{Code: "abc"},
		ImmMap:           immMap,
		ImmSlc:           immutable.SliceOf[int32](10, 20, 30),
		Renamed:          "renamed-val",
		Omit:             "",
		Skipped:          "must-not-serialize",
		AnyMap:           map[string]any{"k1": "v1", "k2": int64(42)},
		Entities:         entities,
		ephemeral:        "src-ephemeral",
	}

	var buf bytes.Buffer
	require.NoError(t, snapshot.EncodeState(&buf, 3, &src))

	// Decode into a dirty destination struct that already has stale exported state AND
	// live unexported ephemeral caches + a pre-allocated *world.Map!
	dstEntities := world.NewMap[world.ID, *testEntity](nil)
	dstEntities.Set(999, &testEntity{Name: "stale-entity"})
	origEntitiesPtr := dstEntities

	staleTime := now.Add(-time.Hour)
	dst := testRichState{
		Shadowed:  "stale-outer",
		Tags:      []string{"stale-tag"},
		NilS:      []string{"stale-must-become-nil"},
		NilB:      []byte{99},
		NilPtr:    &testNested{Label: "stale-ptr"},
		NilWhen:   &staleTime,
		Nested:    testNested{Label: "stale-nested", Count: 999, unexported: "keep-nested-cache"},
		Omit:      "stale-omitempty-must-zero",
		Skipped:   "keep-skipped-field",
		AnyMap:    map[string]any{"stale_key": "must-disappear"},
		Entities:  dstEntities,
		ephemeral: "keep-root-cache",
	}

	require.NoError(t, snapshot.DecodeState(bytes.NewReader(buf.Bytes()), 3, &dst))

	// Unexported caches and msgpack:"-" fields must be untouched!
	assert.Equal(t, "keep-root-cache", dst.ephemeral)
	assert.Equal(t, "keep-nested-cache", dst.Nested.unexported)
	assert.Equal(t, "keep-skipped-field", dst.Skipped)

	// Pre-allocated *world.Map pointer identity preserved, stale cleared, order exact!
	assert.Same(t, origEntitiesPtr, dst.Entities)
	assert.Equal(t, []world.ID{20, 5}, mapKeys(dst.Entities))

	e20, ok := dst.Entities.Get(20)
	require.True(t, ok)
	assert.Equal(t, "beta", e20.Name)
	assert.Equal(t, map[world.ID]float64{3: 1.5, 1: 0.5}, e20.Credits)
	assert.Equal(t, map[string]int{"str": 12, "dex": 8}, e20.Stats)
	assert.Empty(t, e20.cache)

	// Exported fields restored, stale values cleared!
	assert.Equal(t, 77, dst.Promoted)
	require.NotNil(t, dst.TestEmbeddedPtr)
	assert.Equal(t, 88, dst.FromPtr)
	assert.Equal(t, "outer-wins", dst.Shadowed)
	assert.True(t, dst.Flag)
	assert.Equal(t, src.I8, dst.I8)
	assert.Equal(t, src.I16, dst.I16)
	assert.Equal(t, src.I32, dst.I32)
	assert.Equal(t, src.I64, dst.I64)
	assert.Equal(t, src.I, dst.I)
	assert.Equal(t, src.U8, dst.U8)
	assert.Equal(t, src.U16, dst.U16)
	assert.Equal(t, src.U32, dst.U32)
	assert.Equal(t, src.U64, dst.U64)
	assert.Equal(t, src.U, dst.U)
	assert.InDelta(t, src.F32, dst.F32, 0)
	assert.InDelta(t, src.F64, dst.F64, 0)
	assert.Equal(t, src.ID, dst.ID)
	assert.Equal(t, src.Tick, dst.Tick)
	assert.Equal(t, src.Str, dst.Str)
	assert.Equal(t, src.Raw, dst.Raw)
	assert.NotNil(t, dst.EmptyB)
	assert.Empty(t, dst.EmptyB)
	assert.Nil(t, dst.NilB)
	assert.Equal(t, src.NamedB, dst.NamedB)
	assert.Equal(t, src.FixedB, dst.FixedB)
	assert.Equal(t, src.FixedI, dst.FixedI)
	assert.Equal(t, src.Tags, dst.Tags)
	assert.NotNil(t, dst.EmptyS)
	assert.Empty(t, dst.EmptyS)
	assert.Nil(t, dst.NilS)
	require.NotNil(t, dst.Ptr)
	assert.Equal(t, "ptr-val", dst.Ptr.Label)
	assert.Equal(t, 7, dst.Ptr.Count)
	assert.Empty(t, dst.Ptr.unexported)
	assert.Nil(t, dst.NilPtr)
	assert.Equal(t, "inline", dst.Nested.Label)
	assert.Equal(t, 3, dst.Nested.Count)
	assert.True(t, dst.When.Equal(now))
	require.NotNil(t, dst.WhenPtr)
	assert.True(t, dst.WhenPtr.Equal(later))
	assert.Nil(t, dst.NilWhen)
	assert.Equal(t, src.Bin, dst.Bin)
	assert.Equal(t, src.Txt, dst.Txt)
	assert.Equal(t, src.ImmMap, dst.ImmMap)
	assert.Equal(t, src.ImmSlc, dst.ImmSlc)
	assert.Equal(t, "renamed-val", dst.Renamed)
	assert.Empty(t, dst.Omit)
	assert.Equal(t, map[string]any{"k1": "v1", "k2": int64(42)}, dst.AnyMap)
}

type simTagRow struct {
	Tag string
}

type simGame struct {
	// Engine-managed sync/message handles directly on root Game.
	Counter world.SyncVar[counterVar]

	// Plain-Go persistent state.
	SimTick  uint64
	Scores   map[string]int
	Entities *world.Map[world.ID, *testEntity]

	// Unexported runtime parts & ephemeral caches.
	bag          *bag.Bag
	tags         bag.Table[simTagRow]
	phys         *physics.Space
	runtimeCache string
	lastBeginCnt int
}

func newSimGame(reg *world.Registry) *simGame {
	b := bag.New(reg)

	return &simGame{
		Counter:      world.NewSyncVar[counterVar](reg, "sim.Counter"),
		Scores:       make(map[string]int),
		Entities:     world.NewMap[world.ID, *testEntity](reg),
		bag:          b,
		tags:         bag.NewTable[simTagRow](b, "sim.Tag"),
		phys:         physics.NewSpace(reg, b),
		runtimeCache: "live-cache",
	}
}

func (g *simGame) Init(ctx *world.Context) {
	idA := g.bag.Spawn(ctx)
	idB := g.bag.Spawn(ctx)

	g.tags.Set(idA, simTagRow{Tag: "hero"})
	g.tags.Set(idB, simTagRow{Tag: "crate"})

	circle := physics.ColliderShape{
		ShapeType:    physics.ShapeTypeCircle,
		Radius:       1.0,
		Density:      1.0,
		CategoryBits: 1,
		MaskBits:     1,
	}
	g.phys.Attach(
		idA,
		physics.Transform2D{Position: physics.Vec2{X: 0, Y: 0}},
		physics.Velocity2D{Linear: physics.Vec2{X: 1}},
		physics.NewBody2D(physics.BodyTypeDynamic, circle),
	)
	g.phys.Attach(
		idB,
		physics.Transform2D{Position: physics.Vec2{X: 1.2, Y: 0}},
		physics.Velocity2D{},
		physics.NewBody2D(physics.BodyTypeStatic, circle),
	)

	g.Entities.Set(idB, &testEntity{Name: "crate", HP: 50, Stats: map[string]int{"armor": 3}})
	g.Entities.Set(idA, &testEntity{Name: "hero", HP: 100, Stats: map[string]int{"atk": 10}})
	g.Scores["hero"] = 10
	g.Scores["crate"] = 5
}

func (g *simGame) Update(ctx *world.Context) {
	g.SimTick = uint64(ctx.Tick)
	g.Counter.Set(counterVar{N: int32(ctx.Tick)})
	contacts := g.phys.Step(ctx)
	g.lastBeginCnt = len(contacts.Begin)
}

func (g *simGame) Snapshot(w io.Writer) error {
	return snapshot.EncodeState(w, 1, g, g.bag, g.phys)
}

func (g *simGame) Restore(r io.Reader) error {
	return snapshot.DecodeState(r, 1, g, g.bag, g.phys)
}

func (g *simGame) Close() error {
	g.phys.Close()
	return nil
}

func TestEncodeDecodeStateWithBagAndPhysicsPartsInFullWorld(t *testing.T) {
	t.Parallel()

	w1, err := world.New(world.MakeFactory(newSimGame))
	require.NoError(t, err)

	defer func() { _ = w1.Close() }()

	_, err = w1.Tick()
	require.NoError(t, err)
	_, err = w1.Tick()
	require.NoError(t, err)

	g1 := w1.Game().(*simGame)
	require.NotEmpty(t, g1.phys.Touching(), "overlapping bodies should establish active contact")

	raw, err := snapshot.Encode(w1, "sim-build-1")
	require.NoError(t, err)

	// Restore into a second world whose game has a pre-allocated Entities map and its own cache.
	w2, err := world.New(world.MakeFactory(newSimGame))
	require.NoError(t, err)

	defer func() { _ = w2.Close() }()

	g2 := w2.Game().(*simGame)
	origEntitiesPtr := g2.Entities
	g2.Entities.Set(world.ID(999), &testEntity{Name: "stale"})
	g2.Scores["stale"] = -1
	g2.runtimeCache = "w2-ephemeral"

	restored, err := snapshot.Restore(w2, raw, "sim-build-1")
	require.NoError(t, err)
	assert.True(t, restored)

	// Engine + plain Go + *world.Map + *bag.Bag + *physics.Space all restored cleanly!
	assert.Equal(t, world.TickNum(2), w2.TickNum())
	assert.Equal(t, int32(2), g2.Counter.Get().N)
	assert.Equal(t, uint64(2), g2.SimTick)
	assert.Equal(t, map[string]int{"hero": 10, "crate": 5}, g2.Scores)
	assert.Equal(t, "w2-ephemeral", g2.runtimeCache)
	assert.Same(t, origEntitiesPtr, g2.Entities)
	assert.Equal(t, mapKeys(g1.Entities), mapKeys(g2.Entities))
	assert.Equal(t, g1.bag.Len(), g2.bag.Len())
	assert.Equal(t, g1.phys.Touching(), g2.phys.Touching())

	for id := range g1.bag.All() {
		wantTag, ok1 := g1.tags.Get(id)
		gotTag, ok2 := g2.tags.Get(id)

		require.True(t, ok1)
		require.True(t, ok2)
		assert.Equal(t, wantTag, gotTag)
	}

	// Next tick after restore must not emit spurious ContactBegin for already-touching bodies,
	// and commit compaction hook on g2.Entities must still work!
	_, err = w2.Tick()
	require.NoError(t, err)
	assert.Zero(t, g2.lastBeginCnt, "restored contact must not re-fire Begin")

	g2.Entities.Delete(mapKeys(g2.Entities)[0])

	_, err = w2.Tick()
	require.NoError(t, err)
	assert.Equal(t, 1, g2.Entities.Len())
}

func TestEncodeDecodeStatePartsOnlyWithNilState(t *testing.T) {
	t.Parallel()

	b1 := bag.New(nil)
	t1 := bag.NewTable[simTagRow](b1, "tags")
	b1.Track(10)
	t1.Set(10, simTagRow{Tag: "only-part"})

	var buf bytes.Buffer
	require.NoError(t, snapshot.EncodeState(&buf, 7, nil, b1))

	b2 := bag.New(nil)
	t2 := bag.NewTable[simTagRow](b2, "tags")
	require.NoError(t, snapshot.DecodeState(bytes.NewReader(buf.Bytes()), 7, nil, b2))

	row, ok := t2.Get(10)
	require.True(t, ok)
	assert.Equal(t, simTagRow{Tag: "only-part"}, row)
}

func TestDecodeStateRejectsVersionMismatchCorruptionAndInvalidArgs(t *testing.T) {
	t.Parallel()

	type simpleState struct {
		Value string
		Count int
	}

	b1 := bag.New(nil)
	b1.Track(1)

	var buf bytes.Buffer
	require.NoError(t, snapshot.EncodeState(&buf, 2, &simpleState{Value: "good", Count: 42}, b1))
	valid := buf.Bytes()

	t.Run("version mismatch does not mutate state or parts", func(t *testing.T) {
		t.Parallel()

		dst := simpleState{Value: "keep", Count: 9}
		b2 := bag.New(nil)
		b2.Track(99)

		err := snapshot.DecodeState(bytes.NewReader(valid), 3, &dst, b2)
		require.ErrorIs(t, err, snapshot.ErrVersionMismatch)
		assert.Equal(t, simpleState{Value: "keep", Count: 9}, dst)
		assert.True(t, b2.Alive(99))
	})

	t.Run("truncated input returns ErrCorrupt", func(t *testing.T) {
		t.Parallel()

		var dst simpleState

		err := snapshot.DecodeState(bytes.NewReader(valid[:8]), 2, &dst, bag.New(nil))
		require.ErrorIs(t, err, snapshot.ErrCorrupt)
	})

	t.Run("bit flips anywhere return ErrCorrupt", func(t *testing.T) {
		t.Parallel()

		for _, idx := range []int{0, 6, len(valid) / 2, len(valid) - 1} {
			bad := slices.Clone(valid)
			bad[idx] ^= 0x01

			var dst simpleState

			err := snapshot.DecodeState(bytes.NewReader(bad), 2, &dst, bag.New(nil))
			require.ErrorIs(t, err, snapshot.ErrCorrupt, "flip at byte %d", idx)
		}
	})

	t.Run("bad magic with valid CRC returns ErrCorrupt", func(t *testing.T) {
		t.Parallel()

		bad := slices.Clone(valid)
		copy(bad[:4], "NOPE")
		resealStateCRC(bad)

		var dst simpleState

		err := snapshot.DecodeState(bytes.NewReader(bad), 2, &dst, bag.New(nil))
		require.ErrorIs(t, err, snapshot.ErrCorrupt)
	})

	t.Run("part count mismatch returns ErrCorrupt", func(t *testing.T) {
		t.Parallel()

		var dst simpleState

		err := snapshot.DecodeState(bytes.NewReader(valid), 2, &dst)
		require.ErrorIs(t, err, snapshot.ErrCorrupt)

		err = snapshot.DecodeState(bytes.NewReader(valid), 2, &dst, bag.New(nil), bag.New(nil))
		require.ErrorIs(t, err, snapshot.ErrCorrupt)
	})

	t.Run("trailing bytes with valid CRC return ErrCorrupt", func(t *testing.T) {
		t.Parallel()

		body := append(slices.Clone(valid[:len(valid)-4]), 0xaa, 0xbb)
		sum := crc32.Checksum(body, crc32.MakeTable(crc32.Castagnoli))
		bad := binary.LittleEndian.AppendUint32(body, sum)

		var dst simpleState

		err := snapshot.DecodeState(bytes.NewReader(bad), 2, &dst, bag.New(nil))
		require.ErrorIs(t, err, snapshot.ErrCorrupt)
	})

	t.Run("corrupt msgpack inside valid frame returns ErrCorrupt without OOM", func(t *testing.T) {
		t.Parallel()

		// Forged Array32 claiming 0x7fffffff elements with only 1 byte following.
		forged := []byte{0xdd, 0x7f, 0xff, 0xff, 0xff, 0x01}
		frame := sealStateFrame(1, forged)

		var dst []int

		err := snapshot.DecodeState(bytes.NewReader(frame), 1, &dst)
		require.ErrorIs(t, err, snapshot.ErrCorrupt)
	})

	t.Run("forged Array32 inside world.Map value returns ErrCorrupt without OOM", func(t *testing.T) {
		t.Parallel()

		// FixMap(1) { key: 1, val: Array32(0x7fffffff) [0x01] }.
		forged := []byte{0x81, 0x01, 0xdd, 0x7f, 0xff, 0xff, 0xff, 0x01}
		frame := sealStateFrame(1, forged)

		dst := world.NewMap[world.ID, []int](nil)

		err := snapshot.DecodeState(bytes.NewReader(frame), 1, dst)
		require.ErrorIs(t, err, snapshot.ErrCorrupt)
	})

	t.Run("forged Map32 length for world.Map returns ErrCorrupt without OOM", func(t *testing.T) {
		t.Parallel()

		// Map32(0x7fffffff) followed by EOF.
		forged := []byte{0xdf, 0x7f, 0xff, 0xff, 0xff}
		frame := sealStateFrame(1, forged)

		var dst *world.Map[world.ID, int]

		err := snapshot.DecodeState(bytes.NewReader(frame), 1, &dst)
		require.ErrorIs(t, err, snapshot.ErrCorrupt)
	})

	t.Run("invalid arguments return errors", func(t *testing.T) {
		t.Parallel()

		var dst simpleState

		require.Error(t, snapshot.EncodeState(nil, 1, &dst))
		require.Error(t, snapshot.DecodeState(nil, 1, &dst))
		require.Error(t, snapshot.DecodeState(bytes.NewReader(valid), 2, dst, bag.New(nil)))

		var nilPtr *simpleState
		require.Error(t, snapshot.DecodeState(bytes.NewReader(valid), 2, nilPtr, bag.New(nil)))

		var nilBag *bag.Bag

		require.Error(t, snapshot.EncodeState(&bytes.Buffer{}, 1, &dst, nil))
		require.Error(t, snapshot.EncodeState(&bytes.Buffer{}, 1, &dst, nilBag))
		require.Error(t, snapshot.DecodeState(bytes.NewReader(valid), 2, &dst, nil))
		require.Error(t, snapshot.DecodeState(bytes.NewReader(valid), 2, &dst, nilBag))

		type badType struct {
			Ch chan int
		}

		require.Error(t, snapshot.EncodeState(&bytes.Buffer{}, 1, &badType{Ch: make(chan int)}))
	})

	t.Run("nil unexported embedded pointer returns error instead of panicking", func(t *testing.T) {
		t.Parallel()

		type hiddenPtr struct {
			Val int
		}

		type withHiddenPtr struct {
			*hiddenPtr
		}

		var raw bytes.Buffer
		require.NoError(t, snapshot.EncodeState(&raw, 1, &withHiddenPtr{hiddenPtr: &hiddenPtr{Val: 5}}))

		var dst withHiddenPtr
		require.Error(t, snapshot.DecodeState(bytes.NewReader(raw.Bytes()), 1, &dst))
	})
}

func TestWorldMapNestedByteArraysNamedByteSlicesAndNestedMaps(t *testing.T) {
	t.Parallel()

	type nestedPayload struct {
		Fixed  [4]byte
		Flags  []testMyByte
		Empty  []testMyByte
		NilFlg []testMyByte
		Inner  *world.Map[string, int]
		Sub    map[testCellCoord]string
	}

	type container struct {
		ByID  *world.Map[world.ID, *nestedPayload]
		ByKey *world.Map[[4]byte, []testMyByte]
	}

	inner1 := world.NewMap[string, int](nil)
	inner1.Set("z", 1)
	inner1.Set("a", 2)
	inner1.Set("m", 3)

	src := container{
		ByID:  world.NewMap[world.ID, *nestedPayload](nil),
		ByKey: world.NewMap[[4]byte, []testMyByte](nil),
	}
	src.ByID.Set(20, &nestedPayload{
		Fixed:  [4]byte{1, 2, 3, 4},
		Flags:  []testMyByte{10, 20, 30},
		Empty:  []testMyByte{},
		NilFlg: nil,
		Inner:  inner1,
		Sub:    map[testCellCoord]string{{X: 2, Z: 1}: "b", {X: -1, Z: 4}: "a"},
	})
	src.ByID.Set(5, &nestedPayload{
		Fixed: [4]byte{9, 8, 7, 6},
		Inner: world.NewMap[string, int](nil),
	})
	src.ByID.Set(12, nil)

	kA := [4]byte{0xde, 0xad, 0xbe, 0xef}
	kB := [4]byte{0x01, 0x02, 0x03, 0x04}

	src.ByKey.Set(kA, []testMyByte{7, 8})
	src.ByKey.Set(kB, []testMyByte{1})

	var buf bytes.Buffer
	require.NoError(t, snapshot.EncodeState(&buf, 1, &src))

	// Decode into zero-value container (nil *world.Map fields) AND pre-allocated container.
	var dstNil container
	require.NoError(t, snapshot.DecodeState(bytes.NewReader(buf.Bytes()), 1, &dstNil))

	assert.Equal(t, []world.ID{20, 5, 12}, mapKeys(dstNil.ByID))
	assert.Equal(t, [][4]byte{kA, kB}, mapKeys(dstNil.ByKey))

	p20, ok := dstNil.ByID.Get(20)
	require.True(t, ok)
	require.NotNil(t, p20)
	assert.Equal(t, [4]byte{1, 2, 3, 4}, p20.Fixed)
	assert.Equal(t, []testMyByte{10, 20, 30}, p20.Flags)
	assert.NotNil(t, p20.Empty)
	assert.Empty(t, p20.Empty)
	assert.Nil(t, p20.NilFlg)
	assert.Equal(t, []string{"z", "a", "m"}, mapKeys(p20.Inner))
	assert.Equal(t, map[testCellCoord]string{{X: 2, Z: 1}: "b", {X: -1, Z: 4}: "a"}, p20.Sub)

	p5, ok := dstNil.ByID.Get(5)
	require.True(t, ok)
	require.NotNil(t, p5.Inner)
	p5.Inner.Set("added", 99)
	assert.Equal(t, 1, p5.Inner.Len())

	p12, ok := dstNil.ByID.Get(12)
	require.True(t, ok)
	assert.Nil(t, p12)

	gotA, ok := dstNil.ByKey.Get(kA)
	require.True(t, ok)
	assert.Equal(t, []testMyByte{7, 8}, gotA)

	// Re-encoding decoded nil-initialized container must match original bytes identically.
	p5.Inner.Delete("added")

	var reenc bytes.Buffer
	require.NoError(t, snapshot.EncodeState(&reenc, 1, &dstNil))
	assert.Equal(t, buf.Bytes(), reenc.Bytes())
}

func sealStateFrame(version uint32, statePayload []byte) []byte {
	frame := make([]byte, 0, 16+len(statePayload)+4)
	frame = append(frame, "WSS1"...)
	frame = binary.LittleEndian.AppendUint32(frame, version)
	frame = binary.LittleEndian.AppendUint32(frame, uint32(len(statePayload)))
	frame = binary.LittleEndian.AppendUint32(frame, 0)
	frame = append(frame, statePayload...)
	sum := crc32.Checksum(frame, crc32.MakeTable(crc32.Castagnoli))

	return binary.LittleEndian.AppendUint32(frame, sum)
}

func mapKeys[K comparable, V any](m *world.Map[K, V]) []K {
	out := make([]K, 0, m.Len())
	for k := range m.All() {
		out = append(out, k)
	}

	return out
}

func resealStateCRC(raw []byte) {
	bodyEnd := len(raw) - 4
	sum := crc32.Checksum(raw[:bodyEnd], crc32.MakeTable(crc32.Castagnoli))
	binary.LittleEndian.PutUint32(raw[bodyEnd:], sum)
}
