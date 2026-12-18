package wire_test

import (
	"encoding/hex"
	"flag"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protowire"

	"github.com/argus-labs/world-engine/world"
	"github.com/argus-labs/world-engine/world/fixed"
	"github.com/argus-labs/world-engine/world/wire"
)

var updateGolden = flag.Bool("update", false, "rewrite the golden files from what the codecs write now")

const goldenFile = "golden.txt"

// goldenShard registers the types of the golden values.
func goldenShard() []world.SchemaEntry {
	return []world.SchemaEntry{
		tableOf[Scalars]("kitchen.Scalars", world.Public),
		tableOf[Shapes]("kitchen.Shapes", world.Owner),
		tableOf[Leaf]("kitchen.Leaf", world.Private),
		varOf[Heat]("kitchen.Heat", world.Public),
		entryOf[Grid]("kitchen.Grid", world.KindTimers),
		commandOf[Pair]("kitchen.Order"),
		tableOf[Inventory]("kitchen.Inventory", world.Public),
		tableOf[Keyed]("kitchen.Keyed", world.Public),
	}
}

func goldenLeaf(name string) Leaf {
	twig := Leaf{C: name + "/twig", B: 0.5}

	return Leaf{
		C: name, B: 451, D: -3, A: true,
		Kids: []Leaf{{C: name + "/branch", Kids: []Leaf{twig, {}}}, twig},
		ByID: map[world.Entity]Leaf{world.EntityFromSlot(2, 1): twig, world.EntityFromSlot(1, 1): {}},
	}
}

// goldenValues are the values whose bytes the golden file records, by name.
func goldenValues() map[string]any {
	negZero := math.Copysign(0, -1)

	return map[string]any{
		"scalars/zero": &Scalars{},
		"scalars/ones": &Scalars{
			B: true, I: 1, I8: -1, I16: 1, I32: -1, I64: 1, U: 1, U8: 1, U16: 1, U32: 1, U64: 1, F32: 1, F64: -1,
			S: "x", E: world.EntityFromSlot(1, 1), X: fixed.FromInt(1), Flag: true, Score: -1, Ratio: 1, Heat: 1,
			Label: "y", Level: 1, Tick: 1,
		},
		"scalars/extremes": &Scalars{
			I: math.MinInt64, I8: math.MaxInt8, I16: math.MinInt16, I32: math.MaxInt32, I64: math.MaxInt64,
			U: math.MaxUint64, U8: math.MaxUint8, U16: math.MaxUint16, U32: math.MaxUint32, U64: math.MaxUint64,
			F32: math.MaxFloat32, F64: math.Inf(1), Ratio: math.SmallestNonzeroFloat32, Heat: Heat(math.Inf(-1)),
			X: fixed.Fixed(math.MinInt64),
		},
		"scalars/nan": &Scalars{
			F32: math.Float32frombits(0xffc12345), F64: math.Float64frombits(0xfff0000000000abc),
			Ratio: Ratio(math.Float32frombits(0x7f800001)), Heat: Heat(math.Float64frombits(0x7ff8000000000001)),
		},
		"scalars/negative zero": &Scalars{
			F32: float32(negZero), F64: negZero, Ratio: Ratio(negZero), Heat: Heat(negZero),
		},
		"shapes/zero": &Shapes{},
		"shapes/full": &Shapes{
			Vec: Vec{X: 1, Y: -2}, Leaf: goldenLeaf("held"), Stock: 12, Grid: Grid{1, 0, -1},
			Blob: []byte("blob"), Raw: [5]byte{1, 0, 0, 0, 5}, Levels: [3]Level{0, 1, 2}, Named: []Level{3, 0},
			Ints: []int32{-1, 0, 1 << 20}, Targets: []world.Entity{world.EntityFromSlot(7, 2), 0},
			Pairs: [][2]float32{{1, 2}, {0, 0}}, Deep: [][][]string{{{"a", ""}, {}}, {}},
			Grids: [2][3]int16{{0, 0, 0}, {1, 2, 3}}, Lists: [2][]string{nil, {"b"}},
			Path: []Vec{{}, {X: 3}}, Corners: [4]Vec{{X: 1}, {}, {}, {Y: 1}},
			ByID: map[int16]Leaf{-1: {C: "neg"}, 3: {}}, ByEnt: map[world.Entity]bool{5: true, 3: false},
			ByFixed: map[fixed.Fixed]string{ //nolint:exhaustive // a few keys, not every constant
				fixed.FromRatio(-1, 2): "half", 0: "",
			},
			OfMaps:  map[string]map[int32]bool{"z": {}, "a": {1: true, -1: false}},
			OfBlobs: map[string][]byte{"k": {0}, "e": nil}, Spots: map[string]Vec{"home": {X: 1, Y: 1}},
		},
		"leaf":       new(goldenLeaf("root")),
		"heat":       new(Heat(-273.15)),
		"heat/zero":  new(Heat(0)),
		"heat/neg 0": new(Heat(negZero)),
		"grid":       &Grid{1, 0, -1},
		"grid/zero":  &Grid{},
		"order":      &Pair{X: -1, Y: math.MaxInt32},
		"inventory": &Inventory{
			Gold: 10, Items: map[world.Entity]int{world.EntityFromSlot(3, 1): 2, world.EntityFromSlot(1, 4): -1},
			Bag:   Bag{Counts: map[string]int{"b": 1, "a": 2}, Tags: []string{"t"}},
			Slots: [2]Bag{{}, {Counts: map[string]int{"c": 0}}}, Bags: []Bag{{}, {Tags: []string{""}}},
			ByName: map[string]Bag{"x": {}, "w": {Counts: map[string]int{"q": 3}}},
			Nested: map[int]map[string]bool{2: {"y": true}, -2: {}}, Lists: []map[uint8]string{{}, {255: "max", 0: ""}},
		},
		"keyed": &Keyed{
			Ints: map[int]bool{
				-1: true,
				1:  false,
			},
			Small:    map[int8]bool{-128: true},
			Uints:    map[uint64]bool{1 << 63: true},
			Strings:  map[string]bool{"b": true, "a": true},
			Labels:   map[Label]bool{"l": true},
			Entities: map[world.Entity]bool{world.EntityFromSlot(9, 9): true},
			Fixed: map[fixed.Fixed]bool{ //nolint:exhaustive // a few keys, not every constant
				fixed.FromInt(-1): true, fixed.FromInt(1): true,
			},
		},
	}
}

// TestGoldenBytes checks the reflection codec against the recorded wire format, and against
// protobuf-go. The bytes must not change unless the format does: a change here breaks every
// client and snapshot.
func TestGoldenBytes(t *testing.T) {
	t.Parallel()

	b := bind(t, "kitchen", goldenShard())
	written := map[string][]byte{}

	for name, value := range goldenValues() {
		v := reflect.ValueOf(value)

		entry, ok := b.catalog.ByType(v.Type().Elem())
		require.True(t, ok, name)

		encoded := entry.Codec.Append(nil, v.UnsafePointer())
		b.stockRoundTrip(t, entry.Name, encoded)

		decoded := reflect.New(v.Type().Elem())
		require.NoError(t, entry.Codec.Decode(encoded, decoded.UnsafePointer()), name)
		require.True(t, entry.Codec.Equal(v.UnsafePointer(), decoded.UnsafePointer()), name)

		written[name] = encoded
	}

	// The lock is part of the format too: its spelling and so its hash.
	written["lock"] = []byte(body(b.lock))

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

	// What the float rules look like in bytes: F32, F64, Ratio and Heat, each a tag and then the
	// bits, low byte first.
	scalars, _ := b.lock.Type("kitchen.Scalars")
	floats := func(f32 uint32, f64 uint64) string {
		var out []byte

		for _, name := range []string{"F32", "F64", "Ratio", "Heat"} {
			f, _ := scalars.Field(name)
			if name == "F32" || name == "Ratio" {
				out = protowire.AppendFixed32(
					protowire.AppendTag(out, protowire.Number(f.Number), protowire.Fixed32Type),
					f32,
				)
			} else {
				out = protowire.AppendFixed64(
					protowire.AppendTag(out, protowire.Number(f.Number), protowire.Fixed64Type),
					f64,
				)
			}
		}

		return hex.EncodeToString(out)
	}

	assert.Empty(t, golden["scalars/zero"])
	assert.Empty(t, golden["shapes/zero"])
	assert.Empty(t, golden["grid/zero"])
	assert.Empty(t, golden["heat/zero"])
	assert.Equal(t, floats(wire.CanonicalNaN32, wire.CanonicalNaN64), hex.EncodeToString(golden["scalars/nan"]),
		"four NaNs of different sign and payload: each the canonical one")
	assert.Equal(t, floats(1<<31, 1<<63), hex.EncodeToString(golden["scalars/negative zero"]),
		"negative zeros are written")
	assert.Equal(t, "09"+"0000000000000080", hex.EncodeToString(golden["heat/neg 0"]))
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

	b.WriteString("# The bytes the wire codec writes for the values in golden_test.go, as hex, and the lock of\n")
	b.WriteString("# their types. They must be the same on every architecture. Rewrite with:\n")
	b.WriteString("#   go test ./world/wire -run TestGoldenBytes -update\n")

	for _, name := range names {
		fmt.Fprintf(&b, "%s = %x\n", name, golden[name])
	}

	require.NoError(t, os.MkdirAll("testdata", 0o750))
	require.NoError(t, os.WriteFile(filepath.Join("testdata", goldenFile), []byte(b.String()), 0o600))
}
