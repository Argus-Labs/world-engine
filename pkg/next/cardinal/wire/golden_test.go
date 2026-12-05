package wire_test

import (
	"encoding/hex"
	"flag"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/pkg/next/cardinal"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/fixed"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/wire"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/wire/internal/kitchen"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/wire/internal/kitchen/pantry"
)

var updateGolden = flag.Bool("update", false, "rewrite the golden files from what the codecs write now")

const goldenFile = "golden.txt"

// The golden values are written out by hand, from constants, so that the bytes they encode to
// depend on nothing but the encoder. The two exceptions are deliberate: a NaN that the processor
// computes, whose sign differs between amd64 and arm64, and a negative zero.

// hardwareNaN returns the NaN this processor gives for 0/0: 0xfff8... on amd64, 0x7ff8... on arm64.
func hardwareNaN() float64 {
	zero := runtimeZero[float64]()

	return zero / zero
}

func negativeZero() float64 {
	return math.Copysign(0, -1)
}

func entity(index, generation uint32) cardinal.Entity {
	return cardinal.Entity(uint64(index)<<32 | uint64(generation))
}

func goldenScalars() map[string]kitchen.Scalars {
	nan, negZero := hardwareNaN(), negativeZero()

	return map[string]kitchen.Scalars{
		"scalars/zero": {},
		"scalars/small": {
			B: true, I: -1, I8: -128, I16: 32767, I32: -2147483648, I64: 9223372036854775807,
			U: 1, U8: 255, U16: 65535, U32: 4294967295, U64: 18446744073709551615,
			F32: 1.5, F64: -2.25, S: "héllo, 世界", E: entity(7, 3),
			Flag: true, Score: -42, Ratio: 0.1, Heat: 98.6, Label: "x", Level: 9, Tick: 12345,
		},
		"scalars/ones": {
			I: 1, I8: 1, I16: 1, I32: 1, I64: 1, U: 127, U8: 128, U16: 16383, U32: 16384, U64: 1 << 56,
			F32: 1, F64: 1, S: "\x00", E: entity(0, 1), Score: 1 << 40, Ratio: -1, Heat: -1, Level: 1, Tick: 1,
		},
		// Every NaN is written as the one canonical NaN, whatever its sign and payload.
		"scalars/nan": {
			F32: float32(nan), F64: nan,
			Ratio: kitchen.Ratio(math.Float32frombits(0xffc12345)),
			Heat:  kitchen.Heat(math.Float64frombits(0xfff0000000000001)),
		},
		// Negative zero is not zero: it is written, sign bit and all.
		"scalars/negative zero": {
			F32:   float32(negZero),
			F64:   negZero,
			Ratio: kitchen.Ratio(negZero),
			Heat:  kitchen.Heat(negZero),
		},
		"scalars/float extremes": {
			F32: math.MaxFloat32, F64: math.Inf(1),
			Ratio: kitchen.Ratio(math.Float32frombits(1)), Heat: kitchen.Heat(math.Inf(-1)),
		},
	}
}

// leaf returns a Leaf that holds itself two levels deep, through its List, its Map and its List
// of Lists.
func leaf(name string) kitchen.Leaf {
	twig := kitchen.Leaf{Name: name + "/twig", Heat: 0.5}

	branch := kitchen.Leaf{Name: name + "/branch", Kids: cardinal.ListOf(twig, kitchen.Leaf{})}
	branch.Mem.Set("t", twig)
	branch.Rows = cardinal.ListOf(
		cardinal.ListOf(twig),
		cardinal.List[kitchen.Leaf]{},
		cardinal.ListOf(kitchen.Leaf{}, twig),
	)

	out := kitchen.Leaf{Name: name, Heat: 451, Kids: cardinal.ListOf(branch, twig)}
	out.Mem.Set("b", branch)
	out.Mem.Set("a", kitchen.Leaf{})

	return out
}

func goldenShapes() map[string]kitchen.Shapes {
	nan, negZero := hardwareNaN(), negativeZero()

	floats := kitchen.Shapes{
		Vec:    kitchen.Vec{X: nan, Y: negZero},
		Vecs:   [2]kitchen.Vec{{X: negZero}, {Y: nan}},
		Heats:  [3]kitchen.Heat{kitchen.Heat(nan), kitchen.Heat(negZero), 1},
		Ratios: cardinal.ListOf(kitchen.Ratio(nan), kitchen.Ratio(negZero), 0, 1.25),
		Pairs:  cardinal.ListOf([2]float32{float32(nan), float32(negZero)}, [2]float32{}, [2]float32{0, 2}),
	}

	// Long enough to cross two of a List's 32-element leaves.
	for i := range 70 {
		switch i {
		case 10:
			floats.Doubles.Append(nan)
		case 20:
			floats.Doubles.Append(negZero)
		default:
			floats.Doubles.Append(float64(i) * 0.25)
		}
	}

	floats.ByName.Set("nan", float32(nan))
	floats.ByName.Set("negative zero", float32(negZero))
	floats.ByName.Set("zero", 0)
	floats.ByLabel.Set("v", [2]kitchen.Vec{{X: nan}, {Y: negZero}})

	// An array of negative zeros is not a zero array.
	negatives := kitchen.Shapes{
		Heats: [3]kitchen.Heat{kitchen.Heat(negZero), kitchen.Heat(negZero), kitchen.Heat(negZero)},
	}

	structs := kitchen.Shapes{
		Vec:    kitchen.Vec{X: 1, Y: -1},
		Cell:   kitchen.Cell{Col: -3, Row: 4, On: true},
		Leaf:   leaf("root"),
		Jar:    pantry.Jar{Label: "salt", Grams: 250, Tags: cardinal.ListOf("dry", "")},
		Shelf:  pantry.Shelf{Jars: [2]pantry.Jar{{}, {Label: "top"}}, Level: -2},
		Stock:  1000,
		Hash:   kitchen.Hash{1, 2, 3, 4, 5, 6, 7, 8},
		Raw:    [5]byte{0, 0, 0, 0, 9},
		Blob:   cardinal.ListOf[byte](0, 255, 0),
		Grid:   kitchen.Grid{0, -1, 0, 1},
		Vecs:   [2]kitchen.Vec{{}, {X: 2}},
		Cells:  [3]kitchen.Cell{{Col: 1}, {}, {On: true}},
		Names:  [3]string{"", "b", ""},
		Flags:  [3]kitchen.Flag{false, true, false},
		Levels: [3]kitchen.Level{0, 0, 200},
		Ents:   [2]cardinal.Entity{0, entity(1, 1)},
		Lists:  [2]cardinal.List[string]{{}, cardinal.ListOf("only")},
		Grids:  [2][3]int16{{}, {0, -7, 0}},
	}

	lists := kitchen.Shapes{
		Bools:   cardinal.ListOf(true, false, true),
		Strs:    cardinal.ListOf("", "a", "", "bc"),
		VecList: cardinal.ListOf(kitchen.Vec{}, kitchen.Vec{X: 3}),
		Cells2:  cardinal.ListOf(kitchen.Cell{Row: 1}, kitchen.Cell{}),
		Leaves:  cardinal.ListOf(leaf("x"), kitchen.Leaf{}),
		Jars:    cardinal.ListOf(pantry.Jar{Label: "jam"}),
		Hashes:  cardinal.ListOf(kitchen.Hash{}, kitchen.Hash{0, 0, 0, 0, 0, 0, 0, 1}),
		Blobs:   cardinal.ListOf(cardinal.ListOf[byte](1), cardinal.List[byte]{}, cardinal.ListOf[byte](2, 3)),
		Nested:  cardinal.ListOf(cardinal.ListOf[int32](1, -1), cardinal.List[int32]{}, cardinal.ListOf[int32](0)),
		Deep:    cardinal.ListOf(cardinal.ListOf(cardinal.ListOf("deep", ""), cardinal.List[string]{})),
	}

	for i := range 100 {
		lists.Ints.Append(int32(i*i - 5000))
		lists.Wide.Append(uint64(1) << (i % 64))
	}

	for i := range 65 {
		lists.Targets.Append(entity(uint32(i), uint32(i%3)+1))
	}

	var counts cardinal.Map[string, int]

	counts.Set("two", 2)
	counts.Set("one", 1)
	lists.Maps = cardinal.ListOf(counts, cardinal.Map[string, int]{})

	var maps kitchen.Shapes

	// Entered in an order that is not key order: the map is written in key order regardless.
	for i := range 40 {
		k := i * 7 % 40
		maps.ByName.Set(fmt.Sprintf("key%02d", k), float32(k)/4)
		maps.ByID.Set(int16(k-20), kitchen.Leaf{Name: strconv.Itoa(k)})
		maps.ByKey.Set(uint64(k)<<40, cardinal.ListOf(int64(k), -int64(k)))
		maps.ByLevel.Set(kitchen.Level(k), kitchen.Cell{Col: int16(k)})
		maps.ByEnt.Set(entity(uint32(k), 1), k%2 == 0)
	}

	maps.ByLabel.Set("origin", [2]kitchen.Vec{})
	maps.ByLabel.Set("", [2]kitchen.Vec{{X: 1}, {Y: 1}})

	var inner cardinal.Map[int32, bool]

	inner.Set(-1, true)
	inner.Set(1, false)
	maps.OfMaps.Set("inner", inner)
	maps.OfMaps.Set("empty", cardinal.Map[int32, bool]{})
	maps.OfBlobs.Set("blob", cardinal.ListOf[byte](9, 8))
	maps.OfBlobs.Set("none", cardinal.List[byte]{})
	maps.OfHash.Set(-5, kitchen.Hash{5})
	maps.OfHash.Set(5, kitchen.Hash{})

	return map[string]kitchen.Shapes{
		"shapes/zero": {}, "shapes/floats": floats, "shapes/negative zeros": negatives,
		"shapes/structs": structs, "shapes/lists": lists, "shapes/maps": maps,
	}
}

// Fixed-point numbers of the golden values: the two ends of the range, the smallest step, and 1.5
// either side of zero.
const (
	fixedUp, fixedDown = fixed.Fixed(3 << 31), fixed.Fixed(-3 << 31)
	fixedStep          = fixed.Fixed(1)
	fixedMin, fixedMax = fixed.Fixed(math.MinInt64), fixed.Fixed(math.MaxInt64)
)

func goldenMeasures() kitchen.Measures {
	m := kitchen.Measures{
		Weight:  fixedUp,
		Row:     [3]fixed.Fixed{fixedMin, 0, fixedMax},
		Weights: cardinal.ListOf(fixed.One, 0, fixedDown, fixedStep),
		Tiers: cardinal.ListOf(
			cardinal.ListOf(fixedUp, fixedDown),
			cardinal.List[fixed.Fixed]{},
			cardinal.ListOf[fixed.Fixed](0),
		),
		Steps: cardinal.ListOf([2]fixed.Fixed{fixedStep, -fixedStep}, [2]fixed.Fixed{}),
	}

	m.ByName.Set("half", fixed.One/2)
	m.ByName.Set("zero", 0)
	m.ByWeight.Set(fixedDown, "light")
	m.ByWeight.Set(0, "")
	m.ByWeight.Set(fixedMax, "heavy")

	return m
}

func goldenTickets() []kitchen.Ticket {
	return []kitchen.Ticket{
		{Dish: "soup", Due: 7, Weight: fixedUp, Extras: cardinal.ListOf("bread", "")},
		{},
		{Dish: "stew", Due: 9, Weight: fixedDown},
	}
}

// goldenValues returns every golden value, by name, as a pointer to it.
func goldenValues() map[string]any {
	values := map[string]any{}

	for name, v := range goldenScalars() {
		values[name] = &v
	}

	for name, v := range goldenShapes() {
		values[name] = &v
	}

	root := leaf("root")
	grid := kitchen.Grid{1, 0, -1, 2147483647}
	heat := kitchen.Heat(negativeZero())
	round := kitchen.Round{Number: 3, Best: kitchen.Vec{X: 0.5}}
	round.Board.Set("bob", -1)
	round.Board.Set("alice", 10)

	values["leaf"] = &root
	values["grid"] = &grid
	values["grid/zero"] = &kitchen.Grid{}
	values["heat/negative zero"] = &heat
	values["round"] = &round
	values["empty"] = &kitchen.Empty{}
	values["order"] = &kitchen.Order{Dish: "soup", Count: 2, Notes: cardinal.ListOf("hot", ""), For: entity(4, 2)}
	values["served"] = &kitchen.Served{
		Dish: "soup",
		To:   entity(4, 2),
		Heat: 71.5,
		Jar:  pantry.Jar{Label: "pepper", Grams: 3},
	}
	values["bell"] = &kitchen.Bell{Rings: 3, At: kitchen.Vec{Y: 9}}

	jar := pantry.Jar{Label: "honey", Grams: 0.125, Tags: cardinal.ListOf("sweet")}
	stock := pantry.Stock(77)
	values["jar"] = &jar
	values["stock"] = &stock

	measures := goldenMeasures()
	values["measures"] = &measures
	values["measures/zero"] = &kitchen.Measures{}

	for i, ticket := range goldenTickets() {
		values[fmt.Sprintf("ticket/%d", i)] = &ticket
	}

	return values
}

// goldenShard builds a small kitchen state by hand, with no system that computes anything: rows
// of every table, a destroyed entity whose slot was taken again, a free slot, owners, children
// and a grandchild, singletons, a queue with items, and a few ticks on the clock.
func goldenShard(t *testing.T) *cardinal.Shard {
	t.Helper()

	shard, err := cardinal.NewShard(cardinal.ShardOptions{}, kitchen.Module(), pantry.Module())
	require.NoError(t, err)

	scalars, shapes := goldenScalars(), goldenShapes()

	spawn := func(owner cardinal.Identity, rows ...any) cardinal.Entity {
		e, err := shard.Spawn(owner, rows...)
		require.NoError(t, err)

		return e
	}

	spawn("p:alice", scalars["scalars/small"], shapes["shapes/structs"], kitchen.Empty{})
	gone := spawn("p:bob", scalars["scalars/nan"], leaf("bob"))
	spawn("p:alice", scalars["scalars/negative zero"], shapes["shapes/floats"], kitchen.Grid{0, 0, 7, 0})
	alsoGone := spawn("", kitchen.Empty{})
	spawn("p:carol", shapes["shapes/maps"], pantry.Jar{Label: "carol's", Grams: 1})

	shard.Destroy(gone)
	shard.Destroy(alsoGone)

	// Takes the slot the last destroyed entity left, with the next generation.
	dave := spawn("p:dave", scalars["scalars/ones"], shapes["shapes/lists"], leaf("dave"), pantry.Jar{})

	child := func(parent cardinal.Entity, rows ...any) cardinal.Entity {
		e, err := shard.SpawnChild(parent, rows...)
		require.NoError(t, err)

		return e
	}

	// Children take their parent's owner. The second takes the other freed slot.
	spoon := child(dave, goldenMeasures())
	child(dave, kitchen.Empty{})
	child(spoon, kitchen.Measures{Weight: fixedStep})

	for _, ticket := range goldenTickets() {
		require.NoError(t, cardinal.PushQueue(shard, ticket))
	}

	round := kitchen.Round{Number: 9, Best: kitchen.Vec{X: hardwareNaN(), Y: negativeZero()}}
	round.Board.Set("alice", 3)

	require.NoError(t, cardinal.SetSingleton(shard, round))
	require.NoError(t, cardinal.SetSingleton(shard, kitchen.Heat(hardwareNaN())))
	require.NoError(t, cardinal.SetSingleton(shard, pantry.Stock(12)))

	for range 5 {
		_, err := shard.Tick(cardinal.TickInput{})
		require.NoError(t, err)
	}

	return shard
}

// readGolden returns the checked-in bytes by name.
func readGolden(t *testing.T) map[string][]byte {
	t.Helper()

	text, err := os.ReadFile(filepath.Join("testdata", goldenFile))
	require.NoError(t, err, "no golden file: run the test with -update")

	golden := map[string][]byte{}

	for line := range strings.SplitSeq(string(text), "\n") {
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}

		name, encoded, ok := strings.Cut(line, " = ")
		require.True(t, ok, line)

		b, err := hex.DecodeString(encoded)
		require.NoError(t, err, name)

		golden[name] = b
	}

	return golden
}

func writeGolden(t *testing.T, golden map[string][]byte) {
	t.Helper()

	names := make([]string, 0, len(golden))
	for name := range golden {
		names = append(names, name)
	}

	slices.Sort(names)

	var b strings.Builder

	b.WriteString("# The bytes the wire codecs write for the values in golden_test.go, as hex. They must be the\n")
	b.WriteString(
		"# same on every architecture. Rewrite with: go test ./pkg/next/cardinal/wire -run TestGolden -update\n",
	)

	for _, name := range names {
		fmt.Fprintf(&b, "%s = %x\n", name, golden[name])
	}

	require.NoError(t, os.MkdirAll("testdata", 0o750))
	require.NoError(t, os.WriteFile(filepath.Join("testdata", goldenFile), []byte(b.String()), 0o600))
}

// TestGoldenBytes is the golden-bytes exit criterion: the encodings of hand-written values and of
// a hand-built state are checked in, and both codecs must write exactly those bytes on every
// architecture. The values hold what differs between processors when it is not pinned: a NaN
// computed at run time, and negative zeros.
func TestGoldenBytes(t *testing.T) {
	t.Parallel()

	fx := kitchenFixture(t)
	written := map[string][]byte{}

	for name, value := range goldenValues() {
		v := reflect.ValueOf(value)

		gen, ok := fx.generated.ByType(v.Type().Elem())
		require.True(t, ok, name)

		ref, _ := fx.catalog.ByType(v.Type().Elem())

		encoded := gen.Codec.Append(nil, v.UnsafePointer())
		sameBytesf(t, encoded, ref.Codec.Append(nil, v.UnsafePointer()), "%s: reflection and generated code", name)
		fx.stockRoundTrip(t, gen.Name, encoded)

		// The bytes decode to an equal value, with either decoder.
		for _, codec := range []*wire.RowCodec{gen.Codec, ref.Codec} {
			decoded := reflect.New(v.Type().Elem())
			require.NoError(t, codec.Decode(encoded, decoded.UnsafePointer()), name)
			require.True(t, codec.Equal(v.UnsafePointer(), decoded.UnsafePointer()), name)
		}

		written[name] = encoded
	}

	// Without the canonical NaN the bytes above would differ between amd64 and arm64.
	t.Logf("0/0 on %s has the bits %#x", runtime.GOARCH, math.Float64bits(hardwareNaN()))

	shard := goldenShard(t)

	snapshot, err := wire.EncodeState(fx.generated, shard.View())
	require.NoError(t, err)

	viaReflection, err := wire.EncodeState(fx.catalog, shard.View())
	require.NoError(t, err)
	sameBytesf(t, snapshot, viaReflection, "snapshot: reflection and generated code")

	written["snapshot"] = snapshot

	if *updateGolden {
		writeGolden(t, written)
	}

	golden := readGolden(t)

	for name, encoded := range written {
		want, ok := golden[name]
		require.True(t, ok, "%s is not in the golden file: run the test with -update", name)
		sameBytesf(t, want, encoded, "%s differs from the golden bytes", name)
	}

	assert.Len(t, golden, len(written), "the golden file holds values the test no longer writes")

	// What the float rules look like in bytes: fields 12, 13, 18 and 19 of Scalars, each a tag and
	// then the bits, low byte first.
	const (
		nan32, nan64         = "0000c07f", "000000000000f87f"
		negZero32, negZero64 = "00000080", "0000000000000080"
	)

	assert.Empty(t, golden["scalars/zero"])
	assert.Empty(t, golden["shapes/zero"])
	assert.Equal(t, "65"+nan32+"69"+nan64+"9501"+nan32+"9901"+nan64, hex.EncodeToString(golden["scalars/nan"]),
		"four NaNs of different sign and payload: each the canonical one")
	assert.Equal(t, "65"+negZero32+"69"+negZero64+"9501"+negZero32+"9901"+negZero64,
		hex.EncodeToString(golden["scalars/negative zero"]), "negative zeros are written")
	assert.Equal(t, "09"+negZero64, hex.EncodeToString(golden["heat/negative zero"]))

	// A fixed-point number is its 64 bits, low byte first, and not a varint: 1.5 is 0x1_8000_0000.
	// The ticket's fields are a string, a varint, the fixed-point number and two strings.
	assert.Equal(t, "0a04"+hex.EncodeToString([]byte("soup"))+"1007"+"19"+"0000008001000000"+
		"2205"+hex.EncodeToString([]byte("bread"))+"2200", hex.EncodeToString(golden["ticket/0"]))
	assert.Empty(t, golden["ticket/1"])
	assert.Empty(t, golden["measures/zero"])

	// The checked-in snapshot restores, and the restored state writes the same snapshot.
	restored, err := cardinal.NewShard(cardinal.ShardOptions{}, kitchen.Module(), pantry.Module())
	require.NoError(t, err)

	source, err := wire.DecodeState(fx.generated, golden["snapshot"])
	require.NoError(t, err)
	require.NoError(t, restored.Load(source))
	assert.Equal(t, shard.TickNum(), restored.TickNum())

	again, err := wire.EncodeState(fx.generated, restored.View())
	require.NoError(t, err)
	sameBytesf(t, golden["snapshot"], again, "the restored state")
}
