package wiregen_test

import (
	"math"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/world"
	"github.com/argus-labs/world-engine/world/fixed"
	"github.com/argus-labs/world-engine/world/physics"
	"github.com/argus-labs/world-engine/world/wire"
	"github.com/argus-labs/world-engine/world/wiregen"
	"github.com/argus-labs/world-engine/world/wiregen/testdata/kitchen"
	"github.com/argus-labs/world-engine/world/wiregen/testdata/kitchen/pantry"
	"github.com/argus-labs/world-engine/world/wiregen/testdata/physicsgame"
)

func hasNaN(v reflect.Value) bool {
	switch v.Kind() { //nolint:exhaustive // only floats and containers can hold NaN
	case reflect.Float32, reflect.Float64:
		return math.IsNaN(v.Float())
	case reflect.Struct:
		for _, field := range v.Fields() {
			if hasNaN(field) {
				return true
			}
		}
	case reflect.Slice, reflect.Array:
		for i := range v.Len() {
			if hasNaN(v.Index(i)) {
				return true
			}
		}
	case reflect.Map:
		iter := v.MapRange()
		for iter.Next() {
			if hasNaN(iter.Value()) {
				return true
			}
		}
	}

	return false
}

func checkCodecParity[T any](t *testing.T, genCat, refCat *wire.Catalog, wireName string, samples ...T) {
	t.Helper()

	genEntry, ok := genCat.ByName(wireName)
	require.True(t, ok, "missing generated entry %s", wireName)
	require.True(t, genEntry.Codec.Generated(), "%s must use generated codec", wireName)

	refEntry, ok := refCat.ByName(wireName)
	require.True(t, ok, "missing reflective entry %s", wireName)
	require.False(t, refEntry.Codec.Generated(), "%s must use reflective codec", wireName)

	genCodec, err := wire.CodecFor[T](genCat)
	require.NoError(t, err, "CodecFor %s (gen)", wireName)

	refCodec, err := wire.CodecFor[T](refCat)
	require.NoError(t, err, "CodecFor %s (ref)", wireName)

	for i := range samples {
		v := samples[i]
		genBytes := genCodec.Append(nil, &v)
		refBytes := refCodec.Append(nil, &v)
		require.Equal(t, refBytes, genBytes, "%s sample %d bytes mismatch", wireName, i)

		var genDecoded T
		require.NoError(t, genCodec.Decode(genBytes, &genDecoded), "%s sample %d gen decode", wireName, i)

		var refDecoded T
		require.NoError(t, refCodec.Decode(refBytes, &refDecoded), "%s sample %d ref decode", wireName, i)

		if !hasNaN(reflect.ValueOf(refDecoded)) {
			require.Equal(t, refDecoded, genDecoded, "%s sample %d decoded value mismatch", wireName, i)
		}

		assert.True(t, genCodec.Equal(&refDecoded, &genDecoded), "%s sample %d gen equal decoded", wireName, i)
		assert.True(t, refCodec.Equal(&refDecoded, &genDecoded), "%s sample %d ref equal decoded", wireName, i)
		assert.True(t, genCodec.Equal(&v, &genDecoded), "%s sample %d gen equal round-trip", wireName, i)
		assert.True(t, refCodec.Equal(&v, &genDecoded), "%s sample %d ref equal round-trip", wireName, i)
		assert.Equal(t, genBytes, genCodec.Append(nil, &genDecoded), "%s sample %d re-encode mismatch", wireName, i)
	}

	// Cross-check pairwise equality agreement across all samples.
	for i := range samples {
		for j := range samples {
			assert.Equal(t,
				refCodec.Equal(&samples[i], &samples[j]),
				genCodec.Equal(&samples[i], &samples[j]),
				"%s equal(%d, %d) mismatch", wireName, i, j,
			)
		}
	}
}

func makeKitchenSamples() (kitchen.Scalars, kitchen.Shapes, kitchen.Tree) {
	scalars := kitchen.Scalars{
		Flag: true, I8: -7, I16: -300, I32: -70000, I64: -9000000000, Int: -42,
		U8: 200, U16: 60000, U32: 3000000000, U64: 18000000000, Uint: 99,
		F32: 3.5, F64: -12.75, Text: "hello\x00world",
		Who: world.Entity(123456), Amount: fixed.FromInt(77), Lvl: 9,
	}

	shapes := kitchen.Shapes{
		Blob:   kitchen.Blob{1, 2, 3},
		Raw:    [5]byte{5, 4, 3, 2, 1},
		Hash:   kitchen.Hash{8, 7, 6, 5, 4, 3, 2, 1},
		Levels: [3]kitchen.Level{1, 2, 3},
		Blobs:  [][]byte{{0xaa}, nil, {0xbb, 0xcc}},
		OfHash: map[int8]kitchen.Hash{
			10: {1}, -5: {2}, 0: {3},
		},
		Nums:    kitchen.Ranks{-1, 0, 42},
		Words:   []string{"", "alpha", "beta"},
		Pos:     kitchen.Vec{X: 1.5, Y: -2.5},
		Aim:     kitchen.Vec{X: 0, Y: math.Copysign(0, -1)},
		Corners: [2]kitchen.Vec{{X: 1, Y: 2}, {X: 3, Y: 4}},
		Matrix:  [][]int32{{1, 2}, {}, {3}},
		MapOfMap: map[string]map[int32]kitchen.Vec{
			"z": {2: {X: 9, Y: 8}, -1: {X: -1, Y: -2}},
			"a": {},
			"":  {0: {}},
		},
		ByEntity: map[world.Entity]fixed.Fixed{
			world.Entity(99): fixed.FromInt(3),
			world.Entity(1):  fixed.FromInt(-4),
		},
		Bags:    []kitchen.Bag{{"b": 2, "a": 1}, {}, nil},
		TwoBags: [2]kitchen.Bag{{"x": 1}, nil},
		Cell:    kitchen.Cell{Name: "top", Props: map[string]int32{"k": 7, "a": 1}},
		Cells:   [2]kitchen.Cell{{Name: "c0", Props: map[string]int32{"p": 2}}, {Name: "c1"}},
		CellMap: map[string]kitchen.Cell{
			"second": {Name: "s", Props: map[string]int32{"z": 9}},
			"first":  {Name: "f"},
		},
	}

	tree := kitchen.Tree{
		Label: "root",
		Children: []kitchen.Tree{
			{Label: "left"},
			{Label: "right", Named: map[string]kitchen.Tree{"leaf": {Label: "deep"}}},
		},
		Named: map[string]kitchen.Tree{
			"b": {Label: "branch-b"},
			"a": {Label: "branch-a", Children: []kitchen.Tree{{Label: "sub"}}},
		},
	}

	return scalars, shapes, tree
}

// TestGeneratedCodecsMatchReflectionKitchen boots the multi-package kitchen shard, binds strictly
// with kitchen.WireCatalog (no reflection fallback), and compares every generated codec against
// wire.ReflectCatalog byte-for-byte.
func TestGeneratedCodecsMatchReflectionKitchen(t *testing.T) {
	t.Parallel()

	w, err := world.New(world.MakeFactory(kitchen.NewGame))
	require.NoError(t, err)

	genCat, err := kitchen.WireCatalog(w.Schema())
	require.NoError(t, err)

	refCat, err := wire.BindText(
		w.Schema(),
		kitchen.WireLock(),
		wire.WithSnapshotters("kitchen.Notes"),
		wire.WithReflection(),
	)
	require.NoError(t, err)

	// Every registered non-snapshotter type must have a generated codec (including pantry's unexported type).
	for _, entry := range genCat.Entries() {
		if entry.Kind == wire.KindSnapshotter {
			assert.Nil(t, entry.Codec)
			continue
		}

		require.NotNil(t, entry.Codec, entry.Name)
		assert.True(t, entry.Codec.Generated(), "%s should be coded by generated code", entry.Name)
	}

	negZero := math.Copysign(0, -1)
	scalars, shapes, tree := makeKitchenSamples()

	checkCodecParity(t, genCat, refCat, "kitchen.Scalars",
		kitchen.Scalars{},
		scalars,
		kitchen.Scalars{F32: float32(negZero), F64: negZero},
		kitchen.Scalars{F32: float32(math.NaN()), F64: math.NaN()},
		kitchen.Scalars{F32: float32(math.NaN()), F64: math.Float64frombits(0x7ff8000000000005)},
	)
	checkCodecParity(t, genCat, refCat, "kitchen.Shapes",
		kitchen.Shapes{},
		kitchen.Shapes{
			Blob: kitchen.Blob{}, Nums: kitchen.Ranks{}, Words: []string{},
			OfHash: map[int8]kitchen.Hash{}, MapOfMap: map[string]map[int32]kitchen.Vec{},
		},
		shapes,
	)
	checkCodecParity(t, genCat, refCat, "kitchen.Tree",
		kitchen.Tree{},
		kitchen.Tree{Children: []kitchen.Tree{}, Named: map[string]kitchen.Tree{}},
		tree,
	)
	checkCodecParity(t, genCat, refCat, "kitchen.Ticket",
		kitchen.Ticket{},
		kitchen.Ticket{
			Note: "rush",
			Jar: pantry.Jar{
				Name:   "spice",
				Label:  pantry.Label{Text: "hot", Code: 42},
				Counts: map[string]int32{"pepper": 3, "chili": 5},
			},
		},
	)
	checkCodecParity(t, genCat, refCat, "kitchen.Score", kitchen.Score(0), kitchen.Score(-10), kitchen.Score(999))
	checkCodecParity(t, genCat, refCat, "kitchen.Bag",
		kitchen.Bag(nil),
		kitchen.Bag{},
		kitchen.Bag{"z": 1, "a": 2, "": 0},
	)
	checkCodecParity(t, genCat, refCat, "kitchen.Alarm", kitchen.Alarm{}, kitchen.Alarm{Dish: "ramen"})
	checkCodecParity(t, genCat, refCat, "kitchen.Parcel",
		kitchen.Parcel{},
		kitchen.Parcel{OrderID: 7, Items: []string{"b", "a"}},
	)
	checkCodecParity(t, genCat, refCat, "kitchen.Order",
		kitchen.Order{},
		kitchen.Order{Dish: "soup", Pos: kitchen.Vec{X: 3, Y: 4}, Extra: map[string]int32{"salt": 1}},
	)
	checkCodecParity(t, genCat, refCat, "kitchen.Ping",
		kitchen.Ping{},
		kitchen.Ping{At: 1234, Detail: kitchen.PingDetail{Origin: "host"}},
	)
	checkCodecParity(t, genCat, refCat, "kitchen.Served",
		kitchen.Served{},
		kitchen.Served{Dish: "pie", Cost: fixed.FromInt(12)},
	)
	checkCodecParity(t, genCat, refCat, "pantry.Jar",
		pantry.Jar{},
		pantry.Jar{Name: "jam", Label: pantry.Label{Text: "berry", Code: 7}, Counts: map[string]int32{"oz": 8}},
	)
	checkCodecParity(t, genCat, refCat, "pantry.Stock", pantry.Stock{}, pantry.Stock{Total: -5})

	// Unexported type pantry.Secret: verify via RowCodec + reflect.New.
	genSecret, ok := genCat.ByName("pantry.Secret")
	require.True(t, ok)

	refSecret, ok := refCat.ByName("pantry.Secret")
	require.True(t, ok)

	val := reflect.New(genSecret.Type)
	val.Elem().FieldByName("Memo").SetString("classified")

	tags := reflect.MakeMap(val.Elem().FieldByName("Tags").Type())
	tags.SetMapIndex(reflect.ValueOf(int32(2)), reflect.ValueOf("two"))
	tags.SetMapIndex(reflect.ValueOf(int32(-1)), reflect.ValueOf("neg"))
	val.Elem().FieldByName("Tags").Set(tags)

	genBytes := genSecret.Codec.Append(nil, val.UnsafePointer())
	refBytes := refSecret.Codec.Append(nil, val.UnsafePointer())
	require.Equal(t, refBytes, genBytes)

	// Decode empty bytes for unexported pantry.Secret -> Tags map must be non-nil!
	emptyDst := reflect.New(genSecret.Type)
	require.NoError(t, genSecret.Codec.Decode(nil, emptyDst.UnsafePointer()))
	assert.False(t, emptyDst.Elem().FieldByName("Tags").IsNil(), "unexported struct map must be allocated on decode")
}

// TestGeneratedCodecsAllocateEveryNilMap verifies that generated decoders allocate non-nil maps
// everywhere (top-level registered map, struct fields, nested structs, arrays of maps, arrays of
// structs with maps, slice elements with empty wrappers, and map entries whose value field is
// omitted on the wire).
func TestGeneratedCodecsAllocateEveryNilMap(t *testing.T) {
	t.Parallel()

	w, err := world.New(world.MakeFactory(kitchen.NewGame))
	require.NoError(t, err)

	cat, err := kitchen.WireCatalog(w.Schema())
	require.NoError(t, err)

	// 1. Top-level registered map decoded from empty bytes -> non-nil.
	bagCodec, err := wire.CodecFor[kitchen.Bag](cat)
	require.NoError(t, err)

	var bag kitchen.Bag
	require.NoError(t, bagCodec.Decode(nil, &bag))
	assert.NotNil(t, bag, "top-level map must be non-nil")

	// 2. Struct with direct maps, nested struct maps, array of maps, array of structs with maps -> all non-nil.
	shapesCodec, err := wire.CodecFor[kitchen.Shapes](cat)
	require.NoError(t, err)

	var emptyShapes kitchen.Shapes
	require.NoError(t, shapesCodec.Decode(nil, &emptyShapes))
	assert.NotNil(t, emptyShapes.OfHash)
	assert.NotNil(t, emptyShapes.MapOfMap)
	assert.NotNil(t, emptyShapes.ByEntity)
	assert.NotNil(t, emptyShapes.CellMap)
	assert.NotNil(t, emptyShapes.TwoBags[0])
	assert.NotNil(t, emptyShapes.TwoBags[1])
	assert.NotNil(t, emptyShapes.Cell.Props)
	assert.NotNil(t, emptyShapes.Cells[0].Props)
	assert.NotNil(t, emptyShapes.Cells[1].Props)

	// 3. Slice of maps with an empty element + map of maps with a zero/omitted value + map of structs with maps.
	partial := kitchen.Shapes{
		Bags:     []kitchen.Bag{nil, {}},
		MapOfMap: map[string]map[int32]kitchen.Vec{"empty": nil},
		CellMap:  map[string]kitchen.Cell{"empty": {}},
	}
	encoded := shapesCodec.Append(nil, &partial)

	var decoded kitchen.Shapes
	require.NoError(t, shapesCodec.Decode(encoded, &decoded))
	require.Len(t, decoded.Bags, 2)
	assert.NotNil(t, decoded.Bags[0], "slice element 0 map must be non-nil")
	assert.NotNil(t, decoded.Bags[1], "slice element 1 map must be non-nil")
	assert.NotNil(t, decoded.MapOfMap["empty"], "map value map must be non-nil")
	assert.NotNil(t, decoded.CellMap["empty"].Props, "map value struct map must be non-nil")

	// 4. Hand-crafted map entry missing field 2 completely (key only, no value field on wire).
	shapesType, _ := cat.Lock().Type("kitchen.Shapes")
	mapOfMapField, _ := shapesType.Field("MapOfMap")
	cellMapField, _ := shapesType.Field("CellMap")

	var raw []byte

	var s0 int

	raw, s0 = wire.BeginMessage(raw, mapOfMapField.Number)
	raw = wire.PutString(raw, 1, "omitted")
	raw = wire.EndMessage(raw, s0)

	raw, s0 = wire.BeginMessage(raw, cellMapField.Number)
	raw = wire.PutString(raw, 1, "omitted")
	raw = wire.EndMessage(raw, s0)

	var omitted kitchen.Shapes
	require.NoError(t, shapesCodec.Decode(raw, &omitted))
	assert.NotNil(t, omitted.MapOfMap["omitted"], "map entry missing field 2 must allocate inner map")
	assert.NotNil(t, omitted.CellMap["omitted"].Props, "map entry missing field 2 must allocate inner struct map")
}

// TestGeneratedCodecsMatchReflectionPhysics verifies inline generated codecs for physics.NewSpace.
func TestGeneratedCodecsMatchReflectionPhysics(t *testing.T) {
	t.Parallel()

	w, err := world.New(world.MakeFactory(physicsgame.NewGame))
	require.NoError(t, err)

	genCat, err := physicsgame.WireCatalog(w.Schema())
	require.NoError(t, err)

	refCat, err := wire.BindText(w.Schema(), physicsgame.WireLock(), wire.WithReflection())
	require.NoError(t, err)

	checkCodecParity(t, genCat, refCat, "physicsgame.Score", physicsgame.Score{}, physicsgame.Score{Ticks: 42})
	checkCodecParity(t, genCat, refCat, "physics.Transform2D",
		physics.Transform2D{},
		physics.Transform2D{Position: physics.Vec2{X: 1.25, Y: -3.5}, Rotation: 0.75},
	)
	checkCodecParity(t, genCat, refCat, "physics.Velocity2D",
		physics.Velocity2D{},
		physics.Velocity2D{Linear: physics.Vec2{X: 5, Y: -2}, Angular: 1.5},
	)
	checkCodecParity(t, genCat, refCat, "physics.Body2D",
		physics.Body2D{},
		physics.Body2D{
			BodyType:        physics.BodyTypeDynamic,
			LinearDamping:   0.1,
			AngularDamping:  0.2,
			GravityScale:    1.0,
			Active:          true,
			Awake:           true,
			SleepingAllowed: true,
			Bullet:          true,
			Shapes: []physics.ColliderShape{
				{
					ShapeType:      physics.ShapeTypeBox,
					LocalOffset:    physics.Vec2{X: 1, Y: 2},
					HalfExtents:    physics.Vec2{X: 3, Y: 4},
					CapsuleCenter1: physics.Vec2{X: -1, Y: 0},
					CapsuleCenter2: physics.Vec2{X: 1, Y: 0},
					ChainPoints:    []physics.Vec2{{X: 0, Y: 0}, {X: 2, Y: 3}},
					EdgeVertices:   [2]physics.Vec2{{X: -1, Y: -1}, {X: 1, Y: 1}},
					Friction:       0.5,
					Density:        1.0,
					CategoryBits:   1,
					MaskBits:       0xffff,
				},
			},
		},
	)
	checkCodecParity(t, genCat, refCat, "physics.ActiveContacts",
		physics.ActiveContacts{},
		physics.ActiveContacts{
			Pairs: []physics.ContactPair{
				{
					EntityA: world.Entity(10),
					ShapeA:  0,
					EntityB: world.Entity(20),
					ShapeB:  1,
					SensorA: true,
					FilterA: physics.ShapeFilter{CategoryBits: 1, MaskBits: 3, GroupIndex: -1},
					FilterB: physics.ShapeFilter{CategoryBits: 2, MaskBits: 3, GroupIndex: 1},
				},
			},
		},
	)
}

// TestStructuralNestedStructDivergentFieldNumbers verifies that when one Go struct type (Vec) is
// held in two fields (Min, Max) whose structural lock entries have evolved to DIFFERENT field
// numbers, wiregen emits separate codecs that honor each structural type's field numbers.
func TestStructuralNestedStructDivergentFieldNumbers(t *testing.T) {
	t.Parallel()

	//nolint:usetesting // must stay inside the Go module so packages.Load resolves world imports
	dir, err := os.MkdirTemp("testdata", "run-")
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, os.RemoveAll(dir)) })

	require.NoError(t, os.WriteFile(filepath.Join(dir, "box.go"), []byte(`package box

import "github.com/argus-labs/world-engine/world"

type Vec struct {
	X int32
	Y int32
}

type Box struct {
	Min Vec
	Max Vec
}

func Register(reg *world.Registry) {
	world.NewTable[Box](reg, "box.Box", world.Public)
}
`), 0o600))

	// Lock gives box.Box.Min (X=1, Y=2) and box.Box.Max (X=5, Y=9) different field numbers.
	require.NoError(t, os.WriteFile(filepath.Join(dir, "world.lock"), []byte(`version 3
epoch 1

public table box.Box = 1 {
  Min box.Box.Min = 1
  Max box.Box.Max = 2
}

struct box.Box.Max {
  X sint32 = 5
  Y sint32 = 9
}

struct box.Box.Min {
  X sint32 = 1
  Y sint32 = 2
}
`), 0o600))

	res, err := wiregen.Generate(wiregen.Options{Patterns: []string{"./" + filepath.ToSlash(dir)}})
	require.NoError(t, err)

	var genCode string

	for _, f := range res.Files {
		if filepath.Base(f.Path) == wiregen.GenFileName {
			genCode = string(f.Content)
		}
	}

	assert.Contains(t, genCode, "wire.AppendSint(b, 1, v.X)")
	assert.Contains(t, genCode, "wire.AppendSint(b, 2, v.Y)")
	assert.Contains(t, genCode, "wire.AppendSint(b, 5, v.X)")
	assert.Contains(t, genCode, "wire.AppendSint(b, 9, v.Y)")
}
