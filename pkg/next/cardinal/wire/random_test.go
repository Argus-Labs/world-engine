package wire_test

import (
	"fmt"
	"math"
	"math/rand/v2"
	"reflect"
	"strings"

	"github.com/argus-labs/world-engine/pkg/next/cardinal"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/wire"
)

// Named types the random schemas draw from. reflect cannot instantiate a generic type, so every
// List and Map a random schema holds comes from the fixed pool below.

type (
	Color uint8
	Label string
	Ratio float32
	Delta int16
	Flag  bool
	Score int
	Grid  [3]int32
)

// Leaf has padding between its fields and holds itself through a List.
type Leaf struct {
	A    bool
	B    float64
	C    string
	D    int8
	Kids cardinal.List[Leaf]
}

// Pair is a small struct with no padding.
type Pair struct {
	X int32
	Y int32
}

func typeOf[T any]() reflect.Type {
	return reflect.TypeFor[T]()
}

func scalarPool() []reflect.Type {
	return []reflect.Type{
		typeOf[bool](), typeOf[int](), typeOf[int8](), typeOf[int16](), typeOf[int32](), typeOf[int64](),
		typeOf[uint](), typeOf[uint8](), typeOf[uint16](), typeOf[uint32](), typeOf[uint64](),
		typeOf[float32](), typeOf[float64](), typeOf[string](), typeOf[cardinal.Entity](),
		typeOf[cardinal.TickNum](), typeOf[cardinal.Identity](),
		typeOf[Color](), typeOf[Label](), typeOf[Ratio](), typeOf[Delta](), typeOf[Flag](), typeOf[Score](),
	}
}

func structPool() []reflect.Type {
	return []reflect.Type{typeOf[Leaf](), typeOf[Pair](), typeOf[cardinal.RNG]()}
}

func collectionPool() []reflect.Type {
	return []reflect.Type{
		typeOf[cardinal.List[int]](), typeOf[cardinal.List[uint8]](), typeOf[cardinal.List[int8]](),
		typeOf[cardinal.List[uint16]](), typeOf[cardinal.List[bool]](), typeOf[cardinal.List[float32]](),
		typeOf[cardinal.List[float64]](), typeOf[cardinal.List[string]](), typeOf[cardinal.List[cardinal.Entity]](),
		typeOf[cardinal.List[Leaf]](), typeOf[cardinal.List[Pair]](), typeOf[cardinal.List[Color]](),
		typeOf[cardinal.List[Label]](), typeOf[cardinal.List[Ratio]](), typeOf[cardinal.List[Flag]](),
		typeOf[cardinal.List[cardinal.List[int32]]](), typeOf[cardinal.List[[3]float32]](),
		typeOf[cardinal.List[[2]Leaf]](), typeOf[cardinal.List[cardinal.Map[string, int]]](),
		typeOf[cardinal.List[[4]byte]](), typeOf[cardinal.List[cardinal.List[byte]]](),
		typeOf[cardinal.List[cardinal.List[Leaf]]](), typeOf[cardinal.List[cardinal.List[cardinal.List[string]]]](),
		typeOf[cardinal.List[Grid]](),

		typeOf[cardinal.Map[int, string]](), typeOf[cardinal.Map[string, Leaf]](),
		typeOf[cardinal.Map[uint32, float64]](), typeOf[cardinal.Map[int8, cardinal.List[int]]](),
		typeOf[cardinal.Map[cardinal.Entity, bool]](), typeOf[cardinal.Map[Label, [2]int]](),
		typeOf[cardinal.Map[uint64, cardinal.Map[string, bool]]](), typeOf[cardinal.Map[int64, cardinal.List[Leaf]]](),
		typeOf[cardinal.Map[string, cardinal.List[byte]]](), typeOf[cardinal.Map[string, [4]byte]](),
		typeOf[cardinal.Map[uint8, Pair]](), typeOf[cardinal.Map[int16, float32]](),
	}
}

func pick[T any](r *rand.Rand, from []T) T {
	return from[r.IntN(len(from))]
}

// randomStruct returns a new struct type of 1 to 8 fields. prefix makes its field names, and so
// the type, unlike any other's.
func randomStruct(r *rand.Rand, prefix string, depth int) reflect.Type {
	fields := make([]reflect.StructField, 1+r.IntN(8))
	for i := range fields {
		name := fmt.Sprintf("%sF%d", prefix, i)
		fields[i] = reflect.StructField{Name: name, Type: randomFieldType(r, name, depth)}
	}

	return reflect.StructOf(fields)
}

func randomFieldType(r *rand.Rand, prefix string, depth int) reflect.Type {
	switch n := r.IntN(100); {
	case n < 45:
		return pick(r, scalarPool())
	case n < 55:
		return pick(r, structPool())
	case n < 75:
		return pick(r, collectionPool())
	case n < 88:
		// An array, of anything but a zero-length one.
		return reflect.ArrayOf(1+r.IntN(4), randomElemType(r, prefix, depth))
	case depth > 0:
		return randomStruct(r, prefix, depth-1)
	default:
		return pick(r, scalarPool())
	}
}

func randomElemType(r *rand.Rand, prefix string, depth int) reflect.Type {
	switch n := r.IntN(100); {
	case n < 50:
		return pick(r, scalarPool())
	case n < 65:
		return pick(r, structPool())
	case n < 80:
		return pick(r, collectionPool())
	case n < 90 && depth > 0:
		return randomStruct(r, prefix+"E", depth-1)
	case depth > 0:
		// An array of arrays.
		return reflect.ArrayOf(1+r.IntN(3), randomElemType(r, prefix+"A", depth-1))
	default:
		return pick(r, scalarPool())
	}
}

// filler fills values at random, leaning towards the values that encode specially: zeros, empty
// collections, negative zero, NaNs, and the ends of each integer's range.
type filler struct {
	r *rand.Rand
	// rawNaN lets NaNs keep an arbitrary sign and payload. Without it every NaN is the canonical
	// one, so a decoded value equals the value that was encoded.
	rawNaN bool
	// rawStrings lets strings hold bytes that are not valid UTF-8.
	rawStrings bool
	// budget is how many more list elements and map entries the value being filled may get. A
	// type that holds itself through a List would otherwise grow without bound.
	budget int
}

const (
	maxFillDepth = 4
	fillBudget   = 300
)

func (f *filler) fill(v reflect.Value) {
	f.budget = fillBudget
	f.fillAt(v, maxFillDepth)
}

func (f *filler) fillAt(v reflect.Value, depth int) {
	t := v.Type()

	switch t.Kind() { //nolint:exhaustive // the kinds the wire carries; any other is a bug in the test
	case reflect.Bool:
		v.SetBool(f.r.IntN(2) == 0)
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		v.SetInt(f.int64(t.Bits()))
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		v.SetUint(f.uint64(t.Bits()))
	case reflect.Float32:
		v.SetFloat(float64(f.float32()))
	case reflect.Float64:
		v.SetFloat(f.float64())
	case reflect.String:
		v.SetString(f.str())
	case reflect.Array:
		if f.r.IntN(4) == 0 {
			return // all zero
		}

		for i := range v.Len() {
			f.fillAt(v.Index(i), depth)
		}
	case reflect.Struct:
		f.fillStruct(v, depth)
	default:
		panic("filler: unsupported kind " + t.Kind().String())
	}
}

func (f *filler) fillStruct(v reflect.Value, depth int) {
	t := v.Type()

	switch {
	case isList(t):
		f.fillList(v, depth)
	case isMap(t):
		f.fillMap(v, depth)
	case f.r.IntN(7) == 0:
		// all zero
	default:
		for _, field := range v.Fields() {
			if f.r.IntN(4) > 0 {
				f.fillAt(field, depth)
			}
		}
	}
}

func (f *filler) length(depth int) int {
	if depth <= 0 {
		return 0
	}

	var n int

	switch k := f.r.IntN(20); {
	case k < 6:
		n = 0
	case k < 17:
		n = 1 + f.r.IntN(4)
	case k < 19:
		n = 30 + f.r.IntN(10) // across a List's 32-element leaf
	default:
		n = 150 + f.r.IntN(100)
	}

	n = min(n, f.budget)
	f.budget -= n

	return n
}

func (f *filler) fillList(v reflect.Value, depth int) {
	appendTo := v.Addr().MethodByName("Append")
	elem := appendTo.Type().In(0).Elem()

	n := f.length(depth)
	items := reflect.MakeSlice(reflect.SliceOf(elem), n, n)

	for i := range n {
		f.fillAt(items.Index(i), depth-1)
	}

	appendTo.CallSlice([]reflect.Value{items})
}

func (f *filler) fillMap(v reflect.Value, depth int) {
	set := v.Addr().MethodByName("Set")
	key, value := reflect.New(set.Type().In(0)).Elem(), reflect.New(set.Type().In(1)).Elem()

	for range f.length(depth) {
		key.SetZero()
		value.SetZero()
		f.fillAt(key, depth-1)
		f.fillAt(value, depth-1)
		set.Call([]reflect.Value{key, value})
	}
}

func (f *filler) int64(bits int) int64 {
	lo, hi := int64(math.MinInt64)>>(64-bits), int64(math.MaxInt64)>>(64-bits)

	switch f.r.IntN(8) {
	case 0:
		return 0
	case 1:
		return lo
	case 2:
		return hi
	case 3:
		return -1
	case 4:
		return int64(f.r.IntN(200)) - 100
	default:
		return int64(f.r.Uint64()) >> (64 - bits)
	}
}

func (f *filler) uint64(bits int) uint64 {
	switch f.r.IntN(6) {
	case 0:
		return 0
	case 1:
		return math.MaxUint64 >> (64 - bits)
	case 2:
		return uint64(f.r.IntN(200))
	default:
		return f.r.Uint64() >> (64 - bits)
	}
}

func (f *filler) float64() float64 {
	switch f.r.IntN(12) {
	case 0:
		return 0
	case 1:
		return math.Copysign(0, -1)
	case 2:
		return math.Inf(1)
	case 3:
		return math.Inf(-1)
	case 4:
		if f.rawNaN {
			// Any NaN: the sign and the payload are random.
			return math.Float64frombits(0x7ff0000000000001 | f.r.Uint64())
		}

		// Not math.NaN(), whose bits are 0x7ff8000000000001.
		return math.Float64frombits(wire.CanonicalNaN64)
	case 5:
		return math.SmallestNonzeroFloat64
	case 6:
		return math.MaxFloat64
	default:
		return f.r.NormFloat64() * 1000
	}
}

func (f *filler) float32() float32 {
	switch f.r.IntN(12) {
	case 0:
		return 0
	case 1:
		return float32(math.Copysign(0, -1))
	case 2:
		return float32(math.Inf(1))
	case 3:
		return float32(math.Inf(-1))
	case 4:
		if f.rawNaN {
			return math.Float32frombits(0x7f800001 | f.r.Uint32())
		}

		return math.Float32frombits(wire.CanonicalNaN32)
	case 5:
		return math.SmallestNonzeroFloat32
	default:
		return float32(f.r.NormFloat64() * 1000)
	}
}

func (f *filler) str() string {
	switch f.r.IntN(10) {
	case 0, 1:
		return ""
	case 2:
		return "héllo, 世界 🎮"
	case 3:
		return strings.Repeat("long ", 30+f.r.IntN(40)) // past a one-byte length
	case 4:
		if f.rawStrings {
			return "cut\xe4\xb8" // a character cut short
		}

		return "\x00"
	default:
		const letters = "abcdefghijklmnopqrstuvwxyz_"

		b := make([]byte, 1+f.r.IntN(12))
		for i := range b {
			b[i] = letters[f.r.IntN(len(letters))]
		}

		return string(b)
	}
}
