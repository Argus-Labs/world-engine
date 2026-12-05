package detmath_test

import (
	"math"
	"testing"

	"github.com/argus-labs/world-engine/pkg/box2d"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/detmath"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// These tests check the accuracy each function's comment states: against package math, and
// against exact references computed with math/big.
//
// The standard library is not one reference but three. Its results differ by a few ulp between
// amd64, amd64 at GOAMD64=v3 and arm64, so every bound against it is one tolerance that holds on
// all of them. And on amd64 its assembly is wrong at two edges, which the exact references show:
// [math.Exp] returns +Inf above 709.44 although the result is finite up to 709.78, and [math.Log]
// reads the exponent of a subnormal argument as -1023.

const (
	accuracyRandom = 60000
	// referenceEvery thins the sweep for the math/big references, which cost microseconds each.
	referenceEvery = 16
)

// ordered maps a float64 onto the integers so that adjacent floats are adjacent integers, across
// zero too.
func ordered(x float64) int64 {
	bits := math.Float64bits(x)
	if bits>>63 != 0 {
		return -int64(bits &^ (1 << 63))
	}

	return int64(bits)
}

// ulps returns how many representable float64 values apart a and b are. Two NaNs are 0 apart; a
// NaN and a number are as far apart as it gets.
func ulps(a, b float64) uint64 {
	switch {
	case math.IsNaN(a) && math.IsNaN(b):
		return 0
	case math.IsNaN(a) || math.IsNaN(b):
		return math.MaxUint64
	}

	d := ordered(a) - ordered(b)
	if d < 0 {
		d = -d
	}

	return uint64(d)
}

// finite reports whether every argument is a finite number.
func finite(xs ...float64) bool {
	for _, x := range xs {
		if math.IsNaN(x) || math.IsInf(x, 0) {
			return false
		}
	}

	return true
}

// requireCanonicalf fails when x is a NaN other than the canonical one.
func requireCanonicalf(t *testing.T, x float64, format string, args ...any) {
	t.Helper()

	if math.IsNaN(x) {
		require.Equalf(t, uint64(canonicalNaN), math.Float64bits(x), format, args...)
	}
}

func TestHypotAccuracy(t *testing.T) {
	t.Parallel()

	var worstMath, worstTrue uint64

	for i, p := range pairInputs(accuracyRandom) {
		got, want := detmath.Hypot(p[0], p[1]), math.Hypot(p[0], p[1])
		requireCanonicalf(t, got, "Hypot(%v, %v)", p[0], p[1])

		d := ulps(got, want)
		worstMath = max(worstMath, d)
		require.LessOrEqual(t, d, uint64(2), "Hypot(%v, %v) = %v, math.Hypot = %v", p[0], p[1], got, want)

		// The exact reference is slow, so it takes a sample.
		if i%referenceEvery != 0 || !finite(p[0], p[1]) {
			continue
		}

		exact := nearest(bigHypot(p[0], p[1]))
		d = ulps(got, exact)
		worstTrue = max(worstTrue, d)
		require.LessOrEqual(t, d, uint64(2), "Hypot(%v, %v) = %v, correctly rounded is %v", p[0], p[1], got, exact)
	}

	t.Logf("Hypot: at most %d ulp from math.Hypot and %d ulp from the correctly rounded value", worstMath, worstTrue)
}

// mathExpOverflowsFrom is just under 1023.5 ln 2. Above it [math.Exp] on amd64 returns +Inf, 0.35
// short of the real overflow threshold, so it cannot be the reference there.
const mathExpOverflowsFrom = 709.43

func TestExpAccuracy(t *testing.T) {
	t.Parallel()

	var worstMath, worstTrue uint64

	for i, x := range expInputs(accuracyRandom) {
		got := detmath.Exp(x)
		requireCanonicalf(t, got, "Exp(%v)", x)

		nearOverflow := x > mathExpOverflowsFrom && !math.IsInf(got, 1)

		if !nearOverflow {
			want := math.Exp(x)
			d := ulps(got, want)
			worstMath = max(worstMath, d)
			require.LessOrEqual(t, d, uint64(2), "Exp(%v) = %v, math.Exp = %v", x, got, want)
		}

		if (i%referenceEvery != 0 && !nearOverflow) || !finite(x) || math.Abs(x) > 800 {
			continue
		}

		exact := nearest(bigExp(bigFloat(x)))
		d := ulps(got, exact)
		worstTrue = max(worstTrue, d)
		require.LessOrEqual(t, d, uint64(1), "Exp(%v) = %v, correctly rounded is %v", x, got, exact)
	}

	t.Logf("Exp: at most %d ulp from math.Exp and %d ulp from the correctly rounded value", worstMath, worstTrue)
}

func TestLogAccuracy(t *testing.T) {
	t.Parallel()

	const smallestNormal = 2.2250738585072014e-308

	var worstMath, worstTrue uint64

	for i, x := range logInputs(accuracyRandom) {
		got := detmath.Log(x)
		requireCanonicalf(t, got, "Log(%v)", x)

		// math.Log on amd64 is wrong for subnormal arguments, so those are checked against the
		// exact reference only.
		subnormal := x > 0 && x < smallestNormal

		if !subnormal {
			want := math.Log(x)
			d := ulps(got, want)
			worstMath = max(worstMath, d)
			require.LessOrEqual(t, d, uint64(1), "Log(%v) = %v, math.Log = %v", x, got, want)
		}

		if (i%referenceEvery != 0 && !subnormal) || !finite(x) || x <= 0 {
			continue
		}

		exact := nearest(bigLog(x))
		d := ulps(got, exact)
		worstTrue = max(worstTrue, d)
		require.LessOrEqual(t, d, uint64(1), "Log(%v) = %v, correctly rounded is %v", x, got, exact)
	}

	t.Logf("Log: at most %d ulp from math.Log and %d ulp from the correctly rounded value", worstMath, worstTrue)
}

func TestPowIntAccuracy(t *testing.T) {
	t.Parallel()

	const referenceUpTo = 70

	var (
		equal     int
		worstTrue uint64
	)

	for _, in := range powInputs(accuracyRandom) {
		got := detmath.PowInt(in.x, in.n)
		requireCanonicalf(t, got, "PowInt(%v, %d)", in.x, in.n)

		// Past 2^53 float64(n) is a different exponent, so there is nothing to compare with.
		if in.n > 1<<53 || in.n < -(1<<53) {
			continue
		}

		want := math.Pow(in.x, float64(in.n))
		require.Zero(t, ulps(got, want), "PowInt(%v, %d) = %v, math.Pow = %v", in.x, in.n, got, want)

		equal++

		magnitude := max(in.n, -in.n)
		if magnitude > referenceUpTo || !finite(in.x) || in.x == 0 {
			continue
		}

		exact := nearest(bigPowInt(in.x, in.n))
		d := ulps(got, exact)
		worstTrue = max(worstTrue, d)
		require.LessOrEqual(t, d, uint64(magnitude),
			"PowInt(%v, %d) = %v, correctly rounded is %v", in.x, in.n, got, exact)
	}

	t.Logf("PowInt: %d results equal to math.Pow; at most %d ulp from the correctly rounded value for |n| <= %d",
		equal, worstTrue, referenceUpTo)
}

// trigAccurateBelow is the magnitude up to which the stated bound of Sin and Cos holds. Beyond
// it the argument reduction, which uses Box2D's rounded pi, drifts from the true angle by about
// 6.6e-14 radians per unit of x.
const trigAccurateBelow = 1e8

func TestSinCosAccuracy(t *testing.T) {
	t.Parallel()

	const bound = 0.0017

	var worstSin, worstCos float64

	for _, x := range angleInputs(accuracyRandom) {
		sin, cos := detmath.Sincos(x)
		requireCanonicalf(t, sin, "Sin(%v)", x)
		requireCanonicalf(t, cos, "Cos(%v)", x)

		require.Equal(t, math.Float64bits(sin), math.Float64bits(detmath.Sin(x)), "Sin and Sincos differ at %v", x)
		require.Equal(t, math.Float64bits(cos), math.Float64bits(detmath.Cos(x)), "Cos and Sincos differ at %v", x)

		if !finite(x) {
			require.True(t, math.IsNaN(sin) && math.IsNaN(cos), "Sincos(%v) = %v, %v", x, sin, cos)

			continue
		}

		// Whatever the argument, the result is a point on the unit circle.
		require.InDelta(t, 1.0, sin*sin+cos*cos, 1e-15, "Sincos(%v) is off the unit circle", x)

		if math.Abs(x) > trigAccurateBelow {
			continue
		}

		wantSin, wantCos := math.Sin(x), math.Cos(x)
		worstSin = max(worstSin, math.Abs(sin-wantSin))
		worstCos = max(worstCos, math.Abs(cos-wantCos))

		require.InDelta(t, wantSin, sin, bound, "Sin(%v)", x)
		require.InDelta(t, wantCos, cos, bound, "Cos(%v)", x)
	}

	// A fine grid over two turns: random angles can miss the worst case of the approximation.
	const gridSteps = 200000

	for k := -gridSteps; k <= gridSteps; k++ {
		x := float64(k) * (2 * math.Pi / gridSteps)
		sin, cos := detmath.Sincos(x)
		worstSin = max(worstSin, math.Abs(sin-math.Sin(x)))
		worstCos = max(worstCos, math.Abs(cos-math.Cos(x)))
	}

	require.Less(t, worstSin, bound)
	require.Less(t, worstCos, bound)
	t.Logf("Sin: at most %.4g from math.Sin; Cos: at most %.4g from math.Cos", worstSin, worstCos)
}

func TestAtan2Accuracy(t *testing.T) {
	t.Parallel()

	const bound = 0.00004

	var worst float64

	check := func(y, x float64) {
		got := detmath.Atan2(y, x)
		requireCanonicalf(t, got, "Atan2(%v, %v)", y, x)

		if math.IsNaN(y) || math.IsNaN(x) {
			require.True(t, math.IsNaN(got), "Atan2(%v, %v) = %v", y, x, got)

			return
		}

		require.LessOrEqual(t, math.Abs(got), 3.14159274, "Atan2(%v, %v) = %v is outside [-pi, pi]", y, x, got)

		// The origin is the one documented difference in value. On the negative x axis the two
		// may pick opposite ends of the same angle, pi and -pi, so the distance is taken around
		// the circle.
		if x == 0 && y == 0 {
			return
		}

		d := math.Abs(math.Remainder(got-math.Atan2(y, x), 2*math.Pi))
		worst = max(worst, d)
		require.LessOrEqual(t, d, bound, "Atan2(%v, %v) = %v, math.Atan2 = %v", y, x, got, math.Atan2(y, x))
	}

	for _, p := range pairInputs(accuracyRandom) {
		check(p[0], p[1])
	}

	// Every direction, finely: points on a circle of radius 3.
	const directions = 200000

	for k := range directions {
		angle := float64(k) * (2 * math.Pi / directions)
		check(3*math.Sin(angle), 3*math.Cos(angle))
	}

	t.Logf("Atan2: at most %.4g radians from math.Atan2", worst)
}

// TestTrigEqualsBox2D pins the port: on finite arguments the functions return the bits pkg/box2d
// returns, so an angle turned into a direction by game code matches the physics engine.
func TestTrigEqualsBox2D(t *testing.T) {
	t.Parallel()

	for _, x := range angleInputs(accuracyRandom) {
		if !finite(x) {
			continue
		}

		sin, cos := detmath.Sincos(x)
		want := box2d.ComputeCosSin(x)

		require.Equal(t, math.Float64bits(want.Sine), math.Float64bits(sin), "Sin(%v)", x)
		require.Equal(t, math.Float64bits(want.Cosine), math.Float64bits(cos), "Cos(%v)", x)
	}

	for _, p := range pairInputs(accuracyRandom) {
		y, x := p[0], p[1]
		if math.IsNaN(y) || math.IsNaN(x) || (math.IsInf(y, 0) && math.IsInf(x, 0)) {
			continue
		}

		require.Equal(t, math.Float64bits(box2d.Atan2(y, x)), math.Float64bits(detmath.Atan2(y, x)),
			"Atan2(%v, %v)", y, x)
	}
}

func TestSpecialValues(t *testing.T) {
	t.Parallel()

	inf, negInf, nan := math.Inf(1), math.Inf(-1), math.NaN()
	negZero := math.Copysign(0, -1)
	canonical := detmath.NaN()

	same := func(want, got float64, what string) {
		t.Helper()
		assert.Equal(t, math.Float64bits(want), math.Float64bits(got), "%s = %v, want %v", what, got, want)
	}

	assert.Equal(t, uint64(canonicalNaN), math.Float64bits(canonical))

	// Exp.
	same(1, detmath.Exp(0), "Exp(0)")
	same(1, detmath.Exp(negZero), "Exp(-0)")
	same(inf, detmath.Exp(inf), "Exp(+Inf)")
	same(0, detmath.Exp(negInf), "Exp(-Inf)")
	same(inf, detmath.Exp(710), "Exp(710)")
	same(0, detmath.Exp(-746), "Exp(-746)")
	same(canonical, detmath.Exp(nan), "Exp(NaN)")
	same(math.SmallestNonzeroFloat64, detmath.Exp(-745), "Exp(-745)")
	// Finite right up to the real threshold, where math.Exp on amd64 has long returned +Inf.
	same(1.7976931348622732e+308, detmath.Exp(709.782712893384), "Exp(709.782712893384)")
	same(1.3815449825024619e+308, detmath.Exp(709.5194110676416), "Exp(709.5194110676416)")

	// Log.
	same(0, detmath.Log(1), "Log(1)")
	same(negInf, detmath.Log(0), "Log(0)")
	same(negInf, detmath.Log(negZero), "Log(-0)")
	same(inf, detmath.Log(inf), "Log(+Inf)")
	same(canonical, detmath.Log(-1), "Log(-1)")
	same(canonical, detmath.Log(negInf), "Log(-Inf)")
	same(canonical, detmath.Log(nan), "Log(NaN)")
	// The smallest subnormal is 2^-1074; math.Log on amd64 returns -709.09 for it.
	same(-744.4400719213812, detmath.Log(math.SmallestNonzeroFloat64), "Log(5e-324)")

	// Hypot.
	same(5, detmath.Hypot(3, 4), "Hypot(3, 4)")
	same(5, detmath.Hypot(-3, -4), "Hypot(-3, -4)")
	same(0, detmath.Hypot(0, negZero), "Hypot(0, -0)")
	same(inf, detmath.Hypot(negInf, nan), "Hypot(-Inf, NaN)")
	same(inf, detmath.Hypot(nan, inf), "Hypot(NaN, +Inf)")
	same(canonical, detmath.Hypot(nan, 1), "Hypot(NaN, 1)")
	same(math.MaxFloat64, detmath.Hypot(math.MaxFloat64, 0), "Hypot(max, 0)")
	same(inf, detmath.Hypot(math.MaxFloat64, math.MaxFloat64), "Hypot(max, max)")
	same(5e300, detmath.Hypot(3e300, 4e300), "Hypot(3e300, 4e300) must not overflow on the way")

	// PowInt.
	same(1, detmath.PowInt(nan, 0), "PowInt(NaN, 0)")
	same(1, detmath.PowInt(1, math.MinInt64), "PowInt(1, min)")
	same(canonical, detmath.PowInt(nan, 1), "PowInt(NaN, 1)")
	same(8, detmath.PowInt(2, 3), "PowInt(2, 3)")
	same(0.125, detmath.PowInt(2, -3), "PowInt(2, -3)")
	same(-8, detmath.PowInt(-2, 3), "PowInt(-2, 3)")
	same(negInf, detmath.PowInt(negZero, -3), "PowInt(-0, -3)")
	same(inf, detmath.PowInt(negZero, -2), "PowInt(-0, -2)")
	same(negZero, detmath.PowInt(negZero, 3), "PowInt(-0, 3)")
	same(0, detmath.PowInt(negZero, 2), "PowInt(-0, 2)")
	same(negInf, detmath.PowInt(negInf, 3), "PowInt(-Inf, 3)")
	same(inf, detmath.PowInt(negInf, 2), "PowInt(-Inf, 2)")
	same(negZero, detmath.PowInt(negInf, -3), "PowInt(-Inf, -3)")
	same(0, detmath.PowInt(inf, -1), "PowInt(+Inf, -1)")
	same(math.SmallestNonzeroFloat64, detmath.PowInt(2, -1074), "PowInt(2, -1074) is subnormal, not zero")
	same(0, detmath.PowInt(2, -1076), "PowInt(2, -1076)")
	same(inf, detmath.PowInt(2, 1024), "PowInt(2, 1024)")
	same(1, detmath.PowInt(-1, math.MinInt64), "PowInt(-1, min)")
	same(-1, detmath.PowInt(-1, math.MaxInt64), "PowInt(-1, max)")
	same(0, detmath.PowInt(2, math.MinInt64), "PowInt(2, min)")
	same(inf, detmath.PowInt(0.5, math.MinInt64), "PowInt(0.5, min)")

	// Sin and Cos.
	same(0, detmath.Sin(0), "Sin(0)")
	same(negZero, detmath.Sin(negZero), "Sin(-0)")
	same(1, detmath.Cos(0), "Cos(0)")
	same(canonical, detmath.Sin(inf), "Sin(+Inf)")
	same(canonical, detmath.Cos(negInf), "Cos(-Inf)")
	same(canonical, detmath.Sin(nan), "Sin(NaN)")
	// The figures the comment of Sin gives for the shape of the error.
	assert.InDelta(t, 0.0010185, detmath.Sin(0.001), 5e-8, "Sin(0.001) is 1.9% high")
	same(negZero, detmath.Sin(-2e-16), "Sin(-2e-16)")
	assert.Negative(t, detmath.Sin(-3e-16), "Sin(-3e-16)")
	assert.InDelta(t, 1.0186e-17, detmath.Sin(1e-17), 1e-21, "a small positive x keeps its sine")
	assert.InDelta(t, 2.07e-13, 3.14159265359-math.Pi, 1e-15, "Box2D's pi is larger than pi")
	assert.InDelta(t, 6.6e-14, (3.14159265359-math.Pi)/math.Pi, 1e-15, "drift per unit of x")

	// Atan2, with the approximation's own values on the axes.
	const (
		halfPi = 1.57079637
		pi     = 3.14159274
	)

	same(0, detmath.Atan2(0, 0), "Atan2(0, 0)")
	same(0, detmath.Atan2(negZero, negZero), "Atan2(-0, -0)")
	same(0, detmath.Atan2(0, 1), "Atan2(0, 1)")
	same(halfPi, detmath.Atan2(1, 0), "Atan2(1, 0)")
	same(-halfPi, detmath.Atan2(-1, 0), "Atan2(-1, 0)")
	same(pi, detmath.Atan2(0, -1), "Atan2(0, -1)")
	same(pi, detmath.Atan2(negZero, -1), "Atan2(-0, -1)")
	same(halfPi, detmath.Atan2(inf, 1), "Atan2(+Inf, 1)")
	same(-halfPi, detmath.Atan2(negInf, -1), "Atan2(-Inf, -1)")
	same(0, detmath.Atan2(1, inf), "Atan2(1, +Inf)")
	same(pi, detmath.Atan2(1, negInf), "Atan2(1, -Inf)")
	same(detmath.Atan2(1, 1), detmath.Atan2(inf, inf), "Atan2(+Inf, +Inf)")
	same(detmath.Atan2(-1, -1), detmath.Atan2(negInf, negInf), "Atan2(-Inf, -Inf)")
	same(detmath.Atan2(1, -1), detmath.Atan2(inf, negInf), "Atan2(+Inf, -Inf)")
	same(canonical, detmath.Atan2(nan, 1), "Atan2(NaN, 1)")
	same(canonical, detmath.Atan2(1, nan), "Atan2(1, NaN)")
}
