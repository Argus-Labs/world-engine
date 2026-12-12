package cardinal

import (
	"fmt"
	"math"
	"math/rand/v2"
	"reflect"
	"slices"
	"strings"
	"testing"
	"unsafe"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The tests in this file check the type-erased comparison and hashing against a reference that
// knows the types: canon writes a value out field by field, with floats as their bits and Maps
// in key order. Two values are the same exactly when their canonical forms are.

type tpPadded struct {
	A int8
	B int64
	C bool
	D float32
}

type tpInner struct {
	A int8
	B int64
	C bool
	D float32
	S string
}

type tpValue struct {
	I8  int8
	U16 uint16
	I   int
	F   float64
	S   string
	Arr [3]tpInner
	Raw [5]uint8
	L   List[int32]
	LS  List[string]
	LI  List[tpInner]
	M   Map[string, int64]
	MI  Map[int32, tpInner]
	LL  List[List[int16]]
	ML  Map[uint64, List[string]]
}

func canonInner(b *strings.Builder, v tpInner) {
	fmt.Fprintf(b, "(%d %d %t %08x %q)", v.A, v.B, v.C, math.Float32bits(v.D), v.S)
}

func canon(v *tpValue) string {
	var b strings.Builder

	fmt.Fprintf(&b, "%d %d %d %016x %q ", v.I8, v.U16, v.I, math.Float64bits(v.F), v.S)

	for _, in := range v.Arr {
		canonInner(&b, in)
	}

	fmt.Fprintf(&b, " %v L%d[", v.Raw, v.L.Len())

	for x := range v.L.Values() {
		fmt.Fprintf(&b, "%d,", x)
	}

	fmt.Fprintf(&b, "] LS%d[", v.LS.Len())

	for x := range v.LS.Values() {
		fmt.Fprintf(&b, "%q,", x)
	}

	fmt.Fprintf(&b, "] LI%d[", v.LI.Len())

	for x := range v.LI.Values() {
		canonInner(&b, x)
	}

	fmt.Fprintf(&b, "] M%d{", v.M.Len())

	for k, x := range v.M.All() {
		fmt.Fprintf(&b, "%q:%d,", k, x)
	}

	fmt.Fprintf(&b, "} MI%d{", v.MI.Len())

	for k, x := range v.MI.All() {
		fmt.Fprintf(&b, "%d:", k)
		canonInner(&b, x)
	}

	fmt.Fprintf(&b, "} LL%d[", v.LL.Len())

	for inner := range v.LL.Values() {
		fmt.Fprintf(&b, "%v;", slices.Collect(inner.Values()))
	}

	fmt.Fprintf(&b, "] ML%d{", v.ML.Len())

	for k, inner := range v.ML.All() {
		fmt.Fprintf(&b, "%d:%q;", k, slices.Collect(inner.Values()))
	}

	b.WriteString("}")

	return b.String()
}

// tpFloats are the values a bitwise comparison must tell apart or hold together.
func tpFloat(rng *rand.Rand) float64 {
	switch rng.IntN(6) {
	case 0:
		return 0
	case 1:
		return math.Copysign(0, -1)
	case 2:
		return math.NaN()
	case 3:
		return math.Float64frombits(0x7ff8000000000001) // a NaN with another payload
	default:
		return rng.Float64()
	}
}

func tpString(rng *rand.Rand) string {
	return strings.Repeat(string(rune('a'+rng.IntN(4))), rng.IntN(12))
}

func tpGenInner(rng *rand.Rand) tpInner {
	return tpInner{
		A: int8(rng.IntN(5)), B: rng.Int64N(9), C: rng.IntN(2) == 0,
		D: float32(tpFloat(rng)), S: tpString(rng),
	}
}

// tpSize picks a collection size: usually small, sometimes large enough to span several List
// leaves and levels, or several Map chunks.
func tpSize(rng *rand.Rand) int {
	switch rng.IntN(8) {
	case 0:
		return 0
	case 1:
		return 33 + rng.IntN(64)
	case 2:
		return 300 + rng.IntN(900)
	default:
		return rng.IntN(9)
	}
}

func tpGen(rng *rand.Rand) tpValue {
	v := tpValue{
		I8: int8(rng.IntN(100)), U16: uint16(rng.IntN(1000)), I: rng.IntN(1 << 40),
		F: tpFloat(rng), S: tpString(rng),
	}

	for i := range v.Arr {
		v.Arr[i] = tpGenInner(rng)
	}

	for i := range v.Raw {
		v.Raw[i] = uint8(rng.IntN(256))
	}

	for range tpSize(rng) {
		v.L.Append(rng.Int32N(1000))
	}

	for range tpSize(rng) {
		v.LS.Append(tpString(rng))
	}

	for range tpSize(rng) {
		v.LI.Append(tpGenInner(rng))
	}

	for i := range tpSize(rng) {
		v.M.Set(fmt.Sprintf("k%05d", i*7), rng.Int64N(50))
	}

	for i := range tpSize(rng) {
		v.MI.Set(int32(i*3), tpGenInner(rng))
	}

	for range rng.IntN(5) {
		var inner List[int16]
		for range rng.IntN(40) {
			inner.Append(int16(rng.IntN(100)))
		}

		v.LL.Append(inner)
	}

	for i := range rng.IntN(5) {
		var inner List[string]
		for range rng.IntN(4) {
			inner.Append(tpString(rng))
		}

		v.ML.Set(uint64(i), inner)
	}

	return v
}

// tpRebuild returns a value with the same contents as v whose collections were built another way:
// in another order, through inserts and deletes, sharing no storage with v.
func tpRebuild(rng *rand.Rand, v *tpValue) tpValue {
	out := *v
	out.S = strings.Clone(v.S)

	out.L = List[int32]{}
	for x := range v.L.Backward() {
		out.L.Insert(0, v.L.At(x))
	}

	out.LS = List[string]{}
	out.LS.Append("dropped")

	for x := range v.LS.Values() {
		out.LS.Append(strings.Clone(x))
	}

	out.LS.Delete(0, 1)

	out.LI = ListOf(slices.Collect(v.LI.Values())...)

	out.M = Map[string, int64]{}
	keys := slices.Collect(v.M.Keys())
	rng.Shuffle(len(keys), func(i, j int) { keys[i], keys[j] = keys[j], keys[i] })

	for _, k := range keys {
		out.M.Set(k, -1)
		out.M.Set("zz-extra-"+k, 1)
	}

	for _, k := range keys {
		x, _ := v.M.Get(k)
		out.M.Set(k, x)
		out.M.Delete("zz-extra-" + k)
	}

	out.MI = Map[int32, tpInner]{}
	for k, x := range v.MI.All() {
		out.MI.Set(k, x)
	}

	out.LL = List[List[int16]]{}
	for inner := range v.LL.Values() {
		out.LL.Append(ListOf(slices.Collect(inner.Values())...))
	}

	out.ML = Map[uint64, List[string]]{}
	for k, inner := range v.ML.All() {
		out.ML.Set(k, ListOf(slices.Collect(inner.Values())...))
	}

	return out
}

// tpTweak changes one thing in v.
func tpTweak(rng *rand.Rand, v *tpValue) {
	switch rng.IntN(14) {
	case 0:
		v.I8++
	case 1:
		v.I ^= 1 << 33
	case 2:
		v.F = math.Float64frombits(math.Float64bits(v.F) ^ 1<<63) // flips the sign, of a zero too
	case 3:
		v.S += "!"
	case 4:
		i := rng.IntN(len(v.Arr))
		v.Arr[i].C = !v.Arr[i].C
	case 5:
		v.Raw[rng.IntN(5)]++
	case 6:
		if n := v.L.Len(); n > 0 {
			i := rng.IntN(n)
			v.L.Set(i, v.L.At(i)+1)
		} else {
			v.L.Append(0)
		}
	case 7:
		v.LS.Append("")
	case 8:
		if n := v.LI.Len(); n > 0 {
			i := rng.IntN(n)
			in := v.LI.At(i)
			in.D = float32(math.Float32frombits(math.Float32bits(in.D) ^ 1))
			v.LI.Set(i, in)
		} else {
			v.LI.Append(tpInner{})
		}
	case 9:
		v.M.Set("zzz-new", 0)
	case 10:
		if k, ok := v.MI.MaxKey(); ok {
			in, _ := v.MI.Get(k)
			in.B++
			v.MI.Set(k, in)
		} else {
			v.MI.Set(0, tpInner{})
		}
	case 11:
		if n := v.LL.Len(); n > 0 {
			inner := v.LL.At(n - 1)
			inner.Append(1)
			v.LL.Set(n-1, inner)
		} else {
			v.LL.Append(List[int16]{})
		}
	case 12:
		if k, ok := v.M.MaxKey(); ok {
			v.M.Delete(k)
		} else {
			v.M.Set("", 0)
		}
	default:
		v.ML.Set(1<<40, ListOf("x"))
	}
}

func TestTypePlanMatchesReference(t *testing.T) {
	t.Parallel()

	plan, err := newPlanBuilder().plan(reflect.TypeFor[tpValue]())
	require.NoError(t, err)
	require.False(t, plan.flat)
	require.True(t, plan.pointers)

	rng := rand.New(rand.NewPCG(3, 9))
	rounds := 300

	if testing.Short() {
		rounds = 40
	}

	for round := range rounds {
		a := tpGen(rng)
		b := tpRebuild(rng, &a)
		pa, pb := unsafe.Pointer(&a), unsafe.Pointer(&b)

		require.Equal(t, canon(&a), canon(&b), "round %d: the rebuilt value differs from the original", round)
		require.True(t, plan.equal(pa, pb), "round %d: equal values compare unequal", round)
		require.True(t, plan.equal(pa, pa))
		require.Equal(t, plan.hash(hashK0, pa), plan.hash(hashK0, pb), "round %d: equal values hash apart", round)

		// A copy shares all its storage: equal without a walk, and still equal after the original
		// is edited away from it and back.
		c := a
		require.True(t, plan.equal(pa, unsafe.Pointer(&c)))

		tpTweak(rng, &b)

		require.NotEqual(t, canon(&a), canon(&b), "round %d: the tweak changed nothing", round)
		require.False(
			t,
			plan.equal(pa, pb),
			"round %d: different values compare equal\n%s\n%s",
			round,
			canon(&a),
			canon(&b),
		)
		require.NotEqual(
			t,
			plan.hash(hashK0, pa),
			plan.hash(hashK0, pb),
			"round %d: different values hash alike",
			round,
		)
	}
}

// TestTypePlanIgnoresPadding: two values with the same fields are the same whatever bytes sit in
// the gaps between them.
func TestTypePlanIgnoresPadding(t *testing.T) {
	t.Parallel()

	plan, err := newPlanBuilder().plan(reflect.TypeFor[tpPadded]())
	require.NoError(t, err)
	require.False(t, plan.flat, "a struct with padding cannot be compared as one run of bytes")

	var a, b tpPadded

	for i := range unsafe.Sizeof(a) {
		*(*byte)(unsafe.Add(unsafe.Pointer(&a), i)) = 0xAA
		*(*byte)(unsafe.Add(unsafe.Pointer(&b), i)) = 0x55
	}

	a.A, a.B, a.C, a.D = 1, 2, true, 3
	b.A, b.B, b.C, b.D = 1, 2, true, 3

	assert.True(t, plan.equal(unsafe.Pointer(&a), unsafe.Pointer(&b)))
	assert.Equal(t, plan.hash(hashK0, unsafe.Pointer(&a)), plan.hash(hashK0, unsafe.Pointer(&b)))

	b.D = 4
	assert.False(t, plan.equal(unsafe.Pointer(&a), unsafe.Pointer(&b)))
	assert.NotEqual(t, plan.hash(hashK0, unsafe.Pointer(&a)), plan.hash(hashK0, unsafe.Pointer(&b)))
}

func TestTypePlanFlatTypes(t *testing.T) {
	t.Parallel()

	type vec3 struct{ X, Y, Z float64 }

	type mixed struct {
		A int32
		B uint32
		C [4]uint16
	}

	type blank struct {
		A int64
		_ int64
		B int64
	}

	type recursive struct {
		Kids List[recursive]
		N    int32
	}

	b := newPlanBuilder()

	for _, tc := range []struct {
		typ      reflect.Type
		flat     bool
		pointers bool
	}{
		{reflect.TypeFor[vec3](), true, false},
		{reflect.TypeFor[mixed](), true, false},
		{reflect.TypeFor[[7]uint8](), true, false},
		{reflect.TypeFor[struct{}](), true, false},
		{reflect.TypeFor[tpPadded](), false, false},
		{reflect.TypeFor[blank](), false, false},
		{reflect.TypeFor[string](), false, true},
		{reflect.TypeFor[[2]string](), false, true},
		{reflect.TypeFor[List[vec3]](), false, true},
		{reflect.TypeFor[recursive](), false, true},
	} {
		plan, err := b.plan(tc.typ)
		require.NoError(t, err, tc.typ.String())
		assert.Equal(t, tc.flat, plan.flat, "%s flat", tc.typ)
		assert.Equal(t, tc.pointers, plan.pointers, "%s pointers", tc.typ)
	}

	// A blank field is not state.
	plan, err := b.plan(reflect.TypeFor[blank]())
	require.NoError(t, err)

	x, y := blank{A: 1, B: 2}, blank{A: 1, B: 2}
	*(*int64)(unsafe.Add(unsafe.Pointer(&y), unsafe.Sizeof(int64(0)))) = 99

	assert.True(t, plan.equal(unsafe.Pointer(&x), unsafe.Pointer(&y)))

	// A type that holds itself through a List.
	plan, err = b.plan(reflect.TypeFor[recursive]())
	require.NoError(t, err)

	left := recursive{N: 1, Kids: ListOf(recursive{N: 2, Kids: ListOf(recursive{N: 3})})}
	right := recursive{N: 1, Kids: ListOf(recursive{N: 2, Kids: ListOf(recursive{N: 3})})}
	assert.True(t, plan.equal(unsafe.Pointer(&left), unsafe.Pointer(&right)))

	right.Kids.Set(0, recursive{N: 2, Kids: ListOf(recursive{N: 4})})
	assert.False(t, plan.equal(unsafe.Pointer(&left), unsafe.Pointer(&right)))
}

// TestHashBytes pins the byte hash: its output is part of the digest every replica must agree on.
func TestHashBytes(t *testing.T) {
	t.Parallel()

	data := []byte("the quick brown fox jumps over the lazy dog")

	// One call or several: a run cut at a word boundary hashes the same.
	whole := hashBytes(hashK0, unsafe.Pointer(&data[0]), 40)
	split := hashBytes(hashBytes(hashK0, unsafe.Pointer(&data[0]), 16), unsafe.Pointer(&data[16]), 24)
	assert.Equal(t, whole, split)

	// Every length gives a different hash, and a trailing zero byte counts.
	seen := map[uint64]int{}

	for n := range len(data) + 1 {
		h := hashBytes(hashK0, unsafe.Pointer(&data[0]), uintptr(n))
		prev, dup := seen[h]
		require.False(t, dup, "lengths %d and %d collide", prev, n)

		seen[h] = n
	}

	assert.NotEqual(t, hashString(hashK0, "ab"), hashString(hashK0, "ab\x00"))
	assert.NotEqual(t, hashK0, hashString(hashK0, ""))

	// Fixed outputs. A change here changes every digest: it is a protocol change.
	assert.Equal(t, uint64(0x61e0ff1f771100ce), hashString(hashK0, "cardinal"))
	assert.Equal(t, uint64(0x4a5fd9b2ee5da354), hashBytes(hashK1, unsafe.Pointer(&data[0]), uintptr(len(data))))
	assert.Equal(t, uint64(0x21bcd85b6700a4e4), nameSeed("combat.Health"))
}

func TestImmutableLayoutCheck(t *testing.T) {
	t.Parallel()

	require.NoError(t, checkImmutableLayout())
}
