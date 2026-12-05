package golden_test

import (
	"math"
	"strconv"
	"strings"

	"github.com/argus-labs/world-engine/clients/golden/shapes"
	"github.com/argus-labs/world-engine/clients/golden/shapes/depot"
	"github.com/argus-labs/world-engine/pkg/immutable"
	"github.com/argus-labs/world-engine/pkg/next/cardinal"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/fixed"
)

// The values the shapes scenarios carry: for every field the values at the edges of its type,
// and zero values in the places where the wire leaves them out or must not.

// awkward is a string with everything canonical JSON escapes and several things it does not: a
// quote, a backslash, control characters, a character outside the BMP, a line separator and DEL.
const awkward = "héllo \"wörld\"\n\t\\ ✓ \U0001F600   \u007f"

func mapOf[K immutable.Key, V any](entries map[K]V) cardinal.Map[K, V] {
	var m cardinal.Map[K, V]

	for k, v := range entries {
		m.Set(k, v)
	}

	return m
}

func negZero() float64 { return math.Copysign(0, -1) }

func someHash() shapes.Hash { return shapes.Hash{1, 2, 3, 4, 5, 6, 7, 0xff} }

// highScalars has the largest value of every scalar, and NaN where a float can be one.
func highScalars() shapes.Scalars {
	return shapes.Scalars{
		B: true, I: math.MaxInt64, I8: math.MaxInt8, I16: math.MaxInt16, I32: math.MaxInt32, I64: math.MaxInt64,
		U: math.MaxUint64, U8: math.MaxUint8, U16: math.MaxUint16, U32: math.MaxUint32, U64: math.MaxUint64,
		F32: math.MaxFloat32, F64: math.Inf(1), S: awkward, E: ent(math.MaxUint32, math.MaxUint32),
		Fix: fixed.Max, Flag: true, Score: math.MaxInt64, Ratio: shapes.Ratio(math.NaN()),
		Heat: shapes.Heat(math.NaN()), Label: "é", Level: math.MaxUint8, Tick: math.MaxUint64,
	}
}

// lowScalars has the smallest value of every scalar, negative zero, and the smallest floats.
func lowScalars() shapes.Scalars {
	return shapes.Scalars{
		I: math.MinInt64, I8: math.MinInt8, I16: math.MinInt16, I32: math.MinInt32, I64: math.MinInt64,
		U: 1, U8: 1, U16: 1, U32: 1, U64: 1,
		F32: float32(negZero()), F64: negZero(), S: "\x00", E: ent(0x8000_0000, 2),
		Fix: fixed.Min, Score: math.MinInt64, Ratio: math.SmallestNonzeroFloat32,
		Heat: math.SmallestNonzeroFloat64, Label: "\u007f", Tick: 1,
	}
}

func someLeaf() shapes.Leaf {
	return shapes.Leaf{
		Name: "root",
		Heat: 1.5,
		Kids: cardinal.ListOf(shapes.Leaf{Name: "kid"}, shapes.Leaf{}, shapes.Leaf{Heat: -2}),
		Mem: mapOf(map[string]shapes.Leaf{
			"":  {},
			"a": {Name: "in a", Kids: cardinal.ListOf(shapes.Leaf{Name: "deeper"})},
		}),
		Rows: cardinal.ListOf(
			cardinal.ListOf(shapes.Leaf{Name: "r0c0"}, shapes.Leaf{}),
			cardinal.List[shapes.Leaf]{},
			cardinal.ListOf(shapes.Leaf{Name: "r2c0"}),
		),
	}
}

func someJar() depot.Jar {
	return depot.Jar{Label: "jam", Grams: 340.5, Tags: cardinal.ListOf("sweet", "", "red")}
}

// fullShapes has a value in every field, with zero elements in the middle of what holds them.
func fullShapes() shapes.Shapes {
	near, far := ent(1, 1), ent(0x8000_0001, 7)
	nan32 := float32(math.NaN())

	return shapes.Shapes{
		Vec:    shapes.Vec{X: 1.25, Y: negZero()},
		Cell:   shapes.Cell{Col: math.MinInt16, Row: math.MaxInt16, On: true},
		Leaf:   someLeaf(),
		Jar:    someJar(),
		Shelf:  depot.Shelf{Jars: [2]depot.Jar{{}, someJar()}, Level: math.MinInt8},
		Stock:  math.MaxUint32,
		Far:    depot.Vec{X: 1, Y: nan32, Z: float32(negZero())},
		Hash:   someHash(),
		Raw:    [5]byte{0, 0, 0, 0, 9},
		Blob:   cardinal.ListOf[byte](0, 0xff, 1, 0),
		Grid:   shapes.Grid{1, -1, 0, math.MaxInt32},
		Vecs:   [2]shapes.Vec{{}, {X: 1, Y: 2}},
		Cells:  [3]shapes.Cell{{Col: 1}, {}, {On: true}},
		Names:  [3]string{"a", "", "c"},
		Heats:  [3]shapes.Heat{0, shapes.Heat(math.NaN()), shapes.Heat(negZero())},
		Flags:  [3]shapes.Flag{false, true, false},
		Levels: [3]shapes.Level{0, math.MaxUint8, 1},
		Ents:   [2]cardinal.Entity{0, far},

		Ints:    cardinal.ListOf[int32](0, -1, 1, math.MinInt32, math.MaxInt32),
		Longs:   cardinal.ListOf[int64](math.MinInt64, 0, math.MaxInt64),
		Narrow:  cardinal.ListOf[uint16](0, math.MaxUint16),
		Wide:    cardinal.ListOf[uint64](0, math.MaxUint64, 1<<32),
		Bools:   cardinal.ListOf(true, false, true),
		Ratios:  cardinal.ListOf[shapes.Ratio](0, shapes.Ratio(negZero()), shapes.Ratio(nan32), 1.5),
		Doubles: cardinal.ListOf(math.Inf(-1), 0, math.Pi),
		Strs:    cardinal.ListOf("", "a", awkward),
		VecList: cardinal.ListOf(shapes.Vec{}, shapes.Vec{X: 1, Y: 2}),
		Cells2:  cardinal.ListOf(shapes.Cell{}, shapes.Cell{Col: -1, Row: 1, On: true}),
		Leaves:  cardinal.ListOf(shapes.Leaf{}, someLeaf()),
		Jars:    cardinal.ListOf(someJar(), depot.Jar{}),
		Targets: cardinal.ListOf(near, 0, far),
		Hashes:  cardinal.ListOf(shapes.Hash{}, someHash()),
		Blobs:   cardinal.ListOf(cardinal.List[byte]{}, cardinal.ListOf[byte](1, 2)),
		Pairs:   cardinal.ListOf([2]float32{}, [2]float32{1, 2}),
		Nested:  cardinal.ListOf(cardinal.List[int32]{}, cardinal.ListOf[int32](1, 2, 3)),
		Deep: cardinal.ListOf(
			cardinal.ListOf(cardinal.ListOf("a", ""), cardinal.List[string]{}),
			cardinal.List[cardinal.List[string]]{},
		),
		Maps:  cardinal.ListOf(cardinal.Map[string, int]{}, mapOf(map[string]int{"k": math.MinInt64})),
		Lists: [2]cardinal.List[string]{{}, cardinal.ListOf("x", "")},
		Grids: [2][3]int16{{}, {1, -2, 3}},

		// The second and third keys sort the other way round in UTF-16.
		ByName: mapOf(map[string]float32{"": 0, "a": 1.5, "～": nan32, "\U0001F600": -1}),
		ByID:   mapOf(map[int16]shapes.Leaf{math.MinInt16: someLeaf(), 0: {}, math.MaxInt16: {Name: "last"}}),
		ByLong: mapOf(map[int64]uint32{math.MinInt64: 1, 0: 0, math.MaxInt64: math.MaxUint32}),
		ByKey: mapOf(map[uint64]cardinal.List[int64]{
			0:              {},
			math.MaxUint64: cardinal.ListOf[int64](1, -1),
		}),
		ByLabel: mapOf(map[shapes.Label][2]shapes.Vec{"x": {{X: 1, Y: 2}, {X: 3, Y: 4}}, "y": {}}),
		ByEnt:   mapOf(map[cardinal.Entity]bool{0: false, near: true, far: false}),
		ByLevel: mapOf(map[shapes.Level]shapes.Cell{0: {}, math.MaxUint8: {Col: 1}}),
		OfMaps: mapOf(map[string]cardinal.Map[int32, bool]{
			"a": mapOf(map[int32]bool{-1: false, 1: true}),
			"b": {},
		}),
		OfBlobs: mapOf(map[string]cardinal.List[byte]{"": {}, "a": cardinal.ListOf[byte](1, 2)}),
		OfHash:  mapOf(map[int8]shapes.Hash{math.MinInt8: someHash(), 0: {}, math.MaxInt8: {0xff}}),
		OfEnts:  mapOf(map[uint32]cardinal.Entity{0: 0, 1: far}),
	}
}

func fullMeasures() shapes.Measures {
	return shapes.Measures{
		Weight:  fixed.One,
		Row:     [3]fixed.Fixed{fixed.Min, 0, fixed.Max},
		Weights: cardinal.ListOf(0, fixed.Epsilon, -fixed.Epsilon, fixed.FromInt(-5), fixed.FromRatio(1, 3)),
		ByName:  mapOf(map[string]fixed.Fixed{"one": fixed.One, "none": 0}),
		//nolint:exhaustive // a map of some values, not of every constant
		ByWeight: mapOf(map[fixed.Fixed]string{
			fixed.Min: "min", -fixed.Epsilon: "just below zero", 0: "", fixed.Max: "max",
		}),
		Tiers: cardinal.ListOf(cardinal.List[fixed.Fixed]{}, cardinal.ListOf(fixed.One, fixed.Min)),
		Steps: cardinal.ListOf([2]fixed.Fixed{}, [2]fixed.Fixed{fixed.One, -fixed.One}),
	}
}

func fullWords() shapes.Words {
	system := shapes.System{
		Task:   shapes.Task{Action: shapes.Action{Result: shapes.Result{Ok: true, Code: -7}}},
		Entity: shapes.Entity{ID: ent(3, 2), Other: ent(4, 1)},
	}

	return shapes.Words{
		Class: -1, Event: true, In: 2, Out: 3, Ref: "ref", Params: cardinal.ListOf("a", "b"),
		Default: shapes.Vec{X: 1, Y: 2}, Lock: [2]int32{0, 5}, Object: mapOf(map[string]int32{"k": 1}),
		String: "string", Namespace: "namespace", Words: true, Equals: true, GetHashCode: 42,
		ToString: "to string", GetType: 7, ID: 8, HTTPCode: 404, Value: math.MinInt64,
		Table: shapes.Table{Rows: cardinal.ListOf(system, shapes.System{})},
	}
}

func fullEverything() shapes.Everything {
	return shapes.Everything{
		Scalars:  highScalars(),
		Shapes:   fullShapes(),
		Measures: fullMeasures(),
		Words:    fullWords(),
		Heat:     shapes.Heat(negZero()),
		Grid:     shapes.Grid{0, 0, 0, 1},
	}
}

// largeShapes has lists and maps of thousands of elements.
func largeShapes() shapes.Shapes {
	const (
		ints    = 1500
		strs    = 300
		entries = 600
		blob    = 3000
	)

	var s shapes.Shapes

	manyInts := make([]int32, ints)
	for i := range manyInts {
		manyInts[i] = int32(i*7919 - ints*3000)
	}

	manyStrs := make([]string, strs)
	for i := range manyStrs {
		manyStrs[i] = strings.Repeat("s", i%5) + strconv.Itoa(i)
	}

	manyBytes := make([]byte, blob)
	for i := range manyBytes {
		manyBytes[i] = byte(i * 31)
	}

	for i := range entries {
		s.ByLong.Set(int64(i-entries/2)*1_000_003, uint32(i))
		s.ByName.Set("key "+strconv.Itoa(i), float32(i)/8)
	}

	s.Ints, s.Strs, s.Blob = cardinal.ListOf(manyInts...), cardinal.ListOf(manyStrs...), cardinal.ListOf(manyBytes...)

	return s
}

// chain returns a Leaf that holds a Leaf that holds a Leaf, until messages nest exactly depth
// levels below the top one. hop says how each Leaf holds the next.
func chain(depth int, hop func(inner shapes.Leaf) (shapes.Leaf, int)) shapes.Leaf {
	leaf := shapes.Leaf{Name: "bottom"}

	for at := 0; at < depth; {
		outer, added := hop(leaf)
		if at+added > depth {
			outer, added = viaKids(leaf)
		}

		leaf, at = outer, at+added
	}

	return leaf
}

// viaKids holds the next Leaf in a List: one message deeper.
func viaKids(inner shapes.Leaf) (shapes.Leaf, int) {
	return shapes.Leaf{Kids: cardinal.ListOf(inner)}, 1
}

// viaMem holds the next Leaf as the value of a Map entry: the entry and the value, two deeper.
func viaMem(inner shapes.Leaf) (shapes.Leaf, int) {
	return shapes.Leaf{Mem: mapOf(map[string]shapes.Leaf{"k": inner})}, 2
}

// viaRows holds the next Leaf in a List of Lists: the wrapper and the element, two deeper.
func viaRows(inner shapes.Leaf) (shapes.Leaf, int) {
	return shapes.Leaf{Rows: cardinal.ListOf(cardinal.ListOf(inner))}, 2
}
