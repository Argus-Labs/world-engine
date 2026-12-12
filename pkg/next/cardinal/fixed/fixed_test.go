package fixed_test

import (
	"math"
	"math/big"
	"strings"
	"testing"

	"github.com/argus-labs/world-engine/pkg/next/cardinal/fixed"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The tests check every operation against exact arithmetic in math/big, over explicit edge
// operands and a fixed pseudo-random sweep. The generator is integer-only and seeded with a
// constant, so amd64, amd64 at GOAMD64=v3 and arm64 all run the same cases.

const (
	fracBits    = 32
	randomPairs = 20000
)

// splitMix is an integer-only generator: the operand stream is identical on every target.
type splitMix struct{ state uint64 }

func (r *splitMix) next() uint64 {
	r.state += 0x9E3779B97F4A7C15
	z := r.state
	z = (z ^ (z >> 30)) * 0xBF58476D1CE4E5B9
	z = (z ^ (z >> 27)) * 0x94D049BB133111EB

	return z ^ (z >> 31)
}

// operand returns a value whose magnitude is spread over every bit width, so small fractions,
// ordinary values and near-overflow values are all common.
func (r *splitMix) operand() fixed.Fixed {
	v := int64(r.next() >> (r.next() % 64))
	if r.next()&1 == 1 {
		v = -v
	}

	return fixed.Fixed(v)
}

// edgeOperands are the values where saturation, sign handling and rounding ties live.
func edgeOperands() []fixed.Fixed {
	edges := []fixed.Fixed{
		0, 1, 2, 3, fixed.Epsilon, fixed.One, fixed.One / 2, fixed.One/2 + 1, fixed.One/2 - 1,
		fixed.One + 1, fixed.One - 1, 3 * fixed.One / 2, 5 * fixed.One / 2, 2 * fixed.One, 3 * fixed.One,
		10 * fixed.One, fixed.One / 10, fixed.One / 3, 7 * fixed.One / 4,
		fixed.Max, fixed.Max - 1, fixed.Max / 2, fixed.Max/2 + 1, fixed.Max - fixed.One, fixed.Max - fixed.One/2,
		fixed.Min, fixed.Min + 1, fixed.Min / 2, fixed.Min/2 - 1, fixed.Min + fixed.One, fixed.Min + fixed.One/2,
		// 46340.95 is the square root of 2^31: products of these sit on the saturation boundary.
		46340 * fixed.One, 46341 * fixed.One, 46340*fixed.One + 4081037200, 46340*fixed.One + 4081037201,
		// 2^31 - 1, the largest integer, and 2^16, whose square is 2^32.
		math.MaxInt32 * fixed.One, 65536 * fixed.One, 65536*fixed.One - 1, 65536*fixed.One + 1,
		// Raw values around 2^32 and 2^48, where the 128-bit intermediates change shape.
		1 << 16, 1<<16 + 1, 1 << 31, 1<<31 - 1, 1<<31 + 1, 1 << 47, 1 << 48, 1<<48 + 1, 1 << 62,
	}

	for _, e := range append([]fixed.Fixed(nil), edges...) {
		if e != fixed.Min {
			edges = append(edges, -e)
		}
	}

	return edges
}

// operandPairs is every pair of edges plus the random sweep.
func operandPairs() [][2]fixed.Fixed {
	edges := edgeOperands()
	pairs := make([][2]fixed.Fixed, 0, len(edges)*len(edges)+randomPairs)

	for _, a := range edges {
		for _, b := range edges {
			pairs = append(pairs, [2]fixed.Fixed{a, b})
		}
	}

	rng := &splitMix{state: 0x5EED}
	for i := range randomPairs {
		a, b := rng.operand(), rng.operand()
		// A third of the random pairs pin one side to an edge.
		switch i % 6 {
		case 0:
			a = edges[rng.next()%uint64(len(edges))]
		case 1:
			b = edges[rng.next()%uint64(len(edges))]
		}

		pairs = append(pairs, [2]fixed.Fixed{a, b})
	}

	return pairs
}

func bigRaw(f fixed.Fixed) *big.Int { return big.NewInt(int64(f)) }

func scale() *big.Int { return new(big.Int).Lsh(big.NewInt(1), fracBits) }

// roundQuo returns num/den rounded to the nearest integer, ties away from zero.
func roundQuo(num, den *big.Int) *big.Int {
	neg := num.Sign()*den.Sign() < 0
	quo, rem := new(big.Int).QuoRem(new(big.Int).Abs(num), new(big.Int).Abs(den), new(big.Int))

	if rem.Lsh(rem, 1).CmpAbs(den) >= 0 {
		quo.Add(quo, big.NewInt(1))
	}

	if neg {
		quo.Neg(quo)
	}

	return quo
}

// clamp is the documented overflow rule: saturate to Max or Min.
func clamp(raw *big.Int) fixed.Fixed {
	switch {
	case raw.Cmp(bigRaw(fixed.Max)) > 0:
		return fixed.Max
	case raw.Cmp(bigRaw(fixed.Min)) < 0:
		return fixed.Min
	default:
		return fixed.Fixed(raw.Int64())
	}
}

func saturatedBySign(f fixed.Fixed) fixed.Fixed {
	switch {
	case f > 0:
		return fixed.Max
	case f < 0:
		return fixed.Min
	default:
		return 0
	}
}

func TestAddSubMatchExactArithmetic(t *testing.T) {
	t.Parallel()

	for _, p := range operandPairs() {
		a, b := p[0], p[1]

		require.Equal(t, clamp(new(big.Int).Add(bigRaw(a), bigRaw(b))), a.Add(b), "%d + %d", a, b)
		require.Equal(t, clamp(new(big.Int).Sub(bigRaw(a), bigRaw(b))), a.Sub(b), "%d - %d", a, b)
		require.Equal(t, a.Add(b), b.Add(a), "Add commutes: %d, %d", a, b)
	}
}

func TestMulMatchesExactArithmetic(t *testing.T) {
	t.Parallel()

	for _, p := range operandPairs() {
		a, b := p[0], p[1]
		want := clamp(roundQuo(new(big.Int).Mul(bigRaw(a), bigRaw(b)), scale()))

		require.Equal(t, want, a.Mul(b), "%d * %d", a, b)
		require.Equal(t, a.Mul(b), b.Mul(a), "Mul commutes: %d, %d", a, b)
	}
}

func TestDivMatchesExactArithmetic(t *testing.T) {
	t.Parallel()

	for _, p := range operandPairs() {
		a, b := p[0], p[1]

		want := saturatedBySign(a)
		if b != 0 {
			want = clamp(roundQuo(new(big.Int).Lsh(bigRaw(a), fracBits), bigRaw(b)))
		}

		require.Equal(t, want, a.Div(b), "%d / %d", a, b)
	}
}

func TestFromRatioMatchesExactArithmetic(t *testing.T) {
	t.Parallel()

	for _, p := range operandPairs() {
		num, den := int64(p[0]), int64(p[1])

		want := saturatedBySign(p[0])
		if den != 0 {
			want = clamp(roundQuo(new(big.Int).Lsh(big.NewInt(num), fracBits), big.NewInt(den)))
		}

		require.Equal(t, want, fixed.FromRatio(num, den), "%d / %d", num, den)
	}

	// Small ratios, where the reader can check the rounding by hand.
	for num := int64(-40); num <= 40; num++ {
		for den := int64(-40); den <= 40; den++ {
			if den == 0 {
				continue
			}

			want := clamp(roundQuo(new(big.Int).Lsh(big.NewInt(num), fracBits), big.NewInt(den)))
			require.Equal(t, want, fixed.FromRatio(num, den), "%d / %d", num, den)
		}
	}
}

func TestFromInt(t *testing.T) {
	t.Parallel()

	ints := []int64{
		0, 1, -1, 2, 1000, -1000, math.MaxInt32, math.MaxInt32 - 1, math.MaxInt32 + 1, math.MinInt32,
		math.MinInt32 + 1, math.MinInt32 - 1, math.MaxInt64, math.MinInt64, 1 << 40, -(1 << 40),
	}

	rng := &splitMix{state: 0x1217}
	for range randomPairs {
		ints = append(ints, int64(rng.operand()))
	}

	for _, n := range ints {
		want := clamp(new(big.Int).Lsh(big.NewInt(n), fracBits))
		require.Equal(t, want, fixed.FromInt(n), "%d", n)
	}

	assert.Equal(t, fixed.One, fixed.FromInt(1))
	assert.Equal(t, fixed.Min, fixed.FromInt(math.MinInt32))
	assert.Equal(t, fixed.Max-fixed.One+1, fixed.FromInt(math.MaxInt32))
}

func TestFloorCeilRoundMatchExactArithmetic(t *testing.T) {
	t.Parallel()

	for _, p := range operandPairs() {
		a := p[0]

		// Div with a positive divisor is Euclidean, which is the floor.
		floor := new(big.Int).Div(bigRaw(a), scale())
		ceil := new(big.Int).Neg(new(big.Int).Div(new(big.Int).Neg(bigRaw(a)), scale()))

		require.Equal(t, floor.Int64(), a.Floor(), "Floor(%d)", a)
		require.Equal(t, ceil.Int64(), a.Ceil(), "Ceil(%d)", a)
		require.Equal(t, roundQuo(bigRaw(a), scale()).Int64(), a.Round(), "Round(%d)", a)
	}

	// Ties go away from zero; Max rounds up past the largest Fixed integer without overflow.
	half := fixed.One / 2
	assert.Equal(t, int64(1), half.Round())
	assert.Equal(t, int64(-1), (-half).Round())
	assert.Equal(t, int64(2), (fixed.One + half).Round())
	assert.Equal(t, int64(-2), (-fixed.One - half).Round())
	assert.Equal(t, int64(0), (half - 1).Round())
	assert.Equal(t, int64(0), (-half + 1).Round())
	assert.Equal(t, int64(1)<<31, fixed.Max.Round())
	assert.Equal(t, int64(1)<<31, fixed.Max.Ceil())
	assert.Equal(t, int64(1)<<31-1, fixed.Max.Floor())
	assert.Equal(t, -int64(1)<<31, fixed.Min.Floor())
	assert.Equal(t, -int64(1)<<31, fixed.Min.Ceil())
	assert.Equal(t, -int64(1)<<31, fixed.Min.Round())
}

func TestNegAbs(t *testing.T) {
	t.Parallel()

	for _, p := range operandPairs() {
		a := p[0]

		require.Equal(t, clamp(new(big.Int).Neg(bigRaw(a))), a.Neg(), "Neg(%d)", a)
		require.Equal(t, clamp(new(big.Int).Abs(bigRaw(a))), a.Abs(), "Abs(%d)", a)
	}

	assert.Equal(t, fixed.Max, fixed.Min.Neg())
	assert.Equal(t, fixed.Max, fixed.Min.Abs())
}

func TestFloat64IsCorrectlyRounded(t *testing.T) {
	t.Parallel()

	for _, p := range operandPairs() {
		a := p[0]

		// Rat.Float64 returns the nearest float64, ties to even.
		want, _ := new(big.Rat).SetFrac(bigRaw(a), scale()).Float64()
		require.Equal(t, math.Float64bits(want), math.Float64bits(a.Float64()), "Float64(%d)", a)
	}

	assert.InDelta(t, 1.0, fixed.One.Float64(), 0)
	assert.InDelta(t, -2147483648.0, fixed.Min.Float64(), 0)
	assert.InDelta(t, 2147483648.0, fixed.Max.Float64(), 0, "Max is nearer to 2^31 than to the float below it")
}

// floatInputs covers the special values, the saturation boundary, rounding ties and a sweep of
// random bit patterns across every exponent.
func floatInputs() []float64 {
	const (
		tie    = 0.5 / (1 << fracBits) // exactly half of Epsilon
		twoP31 = 1 << 31
	)

	inputs := []float64{
		0, math.Copysign(0, -1), math.NaN(), math.Inf(1), math.Inf(-1),
		math.SmallestNonzeroFloat64, -math.SmallestNonzeroFloat64, math.MaxFloat64, -math.MaxFloat64,
		1, -1, 0.5, -0.5, 0.1, -0.1, 1.0 / 3, 123456.789, -123456.789,
		tie, -tie, 3 * tie, -3 * tie, 5 * tie, math.Nextafter(tie, 0), math.Nextafter(tie, 1),
		math.Nextafter(tie/2, 1), tie / 2, tie / 4,
		twoP31, -twoP31, math.Nextafter(twoP31, 0), math.Nextafter(-twoP31, 0),
		math.Nextafter(twoP31, math.Inf(1)), math.Nextafter(-twoP31, math.Inf(-1)),
		twoP31 - tie, -twoP31 - tie, 1 << 40, -(1 << 40), 1e300, -1e300, 1e-300,
	}

	rng := &splitMix{state: 0xF10A7}
	for range randomPairs {
		bits := rng.next()
		// Half of the sweep keeps the exponent where a Fixed has something to say:
		// 2^-40 to 2^34.
		if rng.next()&1 == 0 {
			exp := 1023 - 40 + rng.next()%75
			bits = bits&^(0x7FF<<52) | exp<<52
		}

		inputs = append(inputs, math.Float64frombits(bits))
	}

	return inputs
}

func TestFromFloat64MatchesExactArithmetic(t *testing.T) {
	t.Parallel()

	for _, x := range floatInputs() {
		var want fixed.Fixed

		switch {
		case math.IsNaN(x):
			want = 0
		case math.IsInf(x, 1):
			want = fixed.Max
		case math.IsInf(x, -1):
			want = fixed.Min
		default:
			exact := new(big.Rat).SetFloat64(x)
			want = clamp(roundQuo(new(big.Int).Lsh(exact.Num(), fracBits), exact.Denom()))
		}

		require.Equal(t, want, fixed.FromFloat64(x), "FromFloat64(%v) [%#x]", x, math.Float64bits(x))
	}
}

func TestFloat64RoundTrip(t *testing.T) {
	t.Parallel()

	// Every Fixed below 2^53 raw units is exactly a float64, so the trip is the identity there.
	rng := &splitMix{state: 0x70F}
	for range randomPairs {
		a := rng.operand() >> 11
		require.Equal(t, a, fixed.FromFloat64(a.Float64()), "%d", a)
	}
}

// parseNearest reads a decimal and rounds it to the nearest multiple of 2^-32, ties away from
// zero. It returns the raw value unclamped, so a decimal just past Max does not count as Max.
func parseNearest(t *testing.T, text string) *big.Int {
	t.Helper()

	exact, ok := new(big.Rat).SetString(text)
	require.True(t, ok, "not a decimal: %q", text)

	return roundQuo(new(big.Int).Lsh(exact.Num(), fracBits), exact.Denom())
}

func TestStringIsShortestRoundTrip(t *testing.T) {
	t.Parallel()

	for _, p := range operandPairs() {
		a := p[0]
		text := a.String()

		require.Zero(t, bigRaw(a).Cmp(parseNearest(t, text)), "String(%d) = %q does not parse back", a, text)
		require.Equal(t, a < 0, strings.HasPrefix(text, "-"), "sign of %q", text)

		whole, frac, hasPoint := strings.Cut(text, ".")
		require.NotEmpty(t, whole)

		if !hasPoint {
			require.Zero(t, int64(a)&(1<<fracBits-1), "%q has no point but %d is not an integer", text, a)

			continue
		}

		require.NotEmpty(t, frac)
		require.LessOrEqual(t, len(frac), 10, text)
		require.False(t, strings.HasSuffix(frac, "0"), "trailing zero in %q", text)

		// Shortest: the same value rounded to one digit fewer no longer identifies a.
		shorter := new(big.Rat).SetFrac(bigRaw(a), scale()).FloatString(len(frac) - 1)
		require.NotZero(t, bigRaw(a).Cmp(parseNearest(t, shorter)), "%q also round-trips for %d", shorter, a)
	}
}

func TestStringExamples(t *testing.T) {
	t.Parallel()

	cases := []struct {
		value fixed.Fixed
		want  string
	}{
		{0, "0"},
		{fixed.One, "1"},
		{-fixed.One, "-1"},
		{fixed.FromInt(42), "42"},
		{fixed.FromRatio(1, 2), "0.5"},
		{fixed.FromRatio(-1, 4), "-0.25"},
		{fixed.FromRatio(1, 10), "0.1"},
		{fixed.FromRatio(1, 3), "0.3333333333"},
		{fixed.FromRatio(-22, 7), "-3.142857143"},
		{fixed.FromFloat64(1.05), "1.05"},
		{fixed.Epsilon, "0.0000000002"},
		{-fixed.Epsilon, "-0.0000000002"},
		{fixed.Max, "2147483647.9999999998"},
		{fixed.Min, "-2147483648"},
	}

	for _, tc := range cases {
		assert.Equal(t, tc.want, tc.value.String(), "raw %d", int64(tc.value))
	}
}

// TestDocumentedBehaviour pins the decisions the package comment states.
func TestDocumentedBehaviour(t *testing.T) {
	t.Parallel()

	two, three, half := fixed.FromInt(2), fixed.FromInt(3), fixed.FromRatio(1, 2)

	// Ordinary arithmetic.
	assert.Equal(t, fixed.FromInt(5), two.Add(three))
	assert.Equal(t, fixed.FromInt(-1), two.Sub(three))
	assert.Equal(t, fixed.FromInt(6), two.Mul(three))
	assert.Equal(t, fixed.FromRatio(2, 3), two.Div(three))
	assert.Equal(t, fixed.One, two.Mul(half))
	assert.Equal(t, fixed.One-fixed.Epsilon, three.Mul(fixed.FromRatio(1, 3)), "a third rounds down, so not one")

	// Overflow saturates and never wraps.
	assert.Equal(t, fixed.Max, fixed.Max.Add(fixed.Epsilon))
	assert.Equal(t, fixed.Min, fixed.Min.Sub(fixed.Epsilon))
	assert.Equal(t, fixed.Max, fixed.Max.Mul(two))
	assert.Equal(t, fixed.Min, fixed.Max.Mul(two.Neg()))
	assert.Equal(t, fixed.Max, fixed.Min.Mul(fixed.Min))
	assert.Equal(t, fixed.Max, fixed.One.Div(fixed.Epsilon).Mul(two))
	assert.Equal(t, fixed.Max, fixed.Min.Div(fixed.FromInt(-1)), "the one overflow of integer division")
	assert.Equal(t, fixed.Min, fixed.FromInt(math.MinInt64))

	// Division by zero saturates by the sign of the dividend.
	assert.Equal(t, fixed.Max, fixed.One.Div(0))
	assert.Equal(t, fixed.Min, fixed.One.Neg().Div(0))
	assert.Equal(t, fixed.Fixed(0), fixed.Fixed(0).Div(0))
	assert.Equal(t, fixed.Max, fixed.FromRatio(1, 0))

	// Ties round away from zero, symmetrically.
	assert.Equal(t, fixed.Epsilon, fixed.Epsilon.Mul(half))
	assert.Equal(t, -fixed.Epsilon, fixed.Epsilon.Neg().Mul(half))
	assert.Equal(t, 2*fixed.Epsilon, (3 * fixed.Epsilon).Mul(half))
	assert.Equal(t, fixed.Epsilon, fixed.Epsilon.Div(two))
	assert.Equal(t, -fixed.Epsilon, fixed.Epsilon.Div(two.Neg()))
	assert.Equal(t, fixed.Fixed(0), fixed.Epsilon.Div(three))

	// Comparison is the integer comparison.
	assert.Less(t, fixed.Min, fixed.Fixed(0))
	assert.Less(t, half, fixed.One)
	assert.Equal(t, half, min(half, fixed.One))
}
