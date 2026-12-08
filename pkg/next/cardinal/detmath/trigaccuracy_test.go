package detmath_test

import (
	"math"
	"math/big"
	"testing"

	"github.com/argus-labs/world-engine/pkg/next/cardinal/detmath"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The bounds the accuracy tests hold the trigonometric functions to, against the true value. They
// are the standard library's own accuracy: the ports change no result.
//
// A result has two sources of error. Evaluating the polynomial costs up to 1 ulp of the result
// (2 for the tangent). Reducing the argument costs an error in the angle, which no longer shrinks
// with the result: next to a zero of the function it is many ulp of a tiny number.
const (
	// reductionSwitch is reduceThreshold in detmath: below it the argument is reduced with pi/4
	// in three parts, from it on by the Payne-Hanek method.
	reductionSwitch = 1 << 29
	// reducedErrorPerRadian bounds the error of the three-part reduction: the reduced angle is
	// off by at most |x| times this. The three parts are 4.2e-32 short of pi/4 and the product
	// with the third is rounded, which comes to 4.4e-31 per radian of x.
	reducedErrorPerRadian = 5e-31
	// nearZeroPerRadian is how small a sine or cosine has to be, per radian of x, before the
	// reduction can cost it half an ulp: reducedErrorPerRadian over half of 2**-53.
	nearZeroPerRadian = 1e-14
	// hugeAngleError bounds the error of the reduced angle from the switch on. The reduction keeps
	// 53 bits of the fraction of an octant, truncated, and rounds its product with pi/4: three
	// parts in 2**53 of at most pi/4.
	hugeAngleError = 3e-16
	// tanCutoffError is what Tan loses by returning a reduced angle z below 1e-7 as it is: the
	// next term, z cubed over 3.
	tanCutoffError = 3.4e-22
	// trigRandom is the number of random arguments each accuracy test adds to the structured
	// part of its sweep. The references cost a fraction of a millisecond each.
	trigRandom = 6000
)

// absError returns |got - exact| as a float64.
func absError(got float64, exact *big.Float) float64 {
	diff := bigFloat(got)
	diff.Sub(diff, exact)

	magnitude, _ := diff.Abs(diff).Float64()

	return magnitude
}

// ulpOf returns the distance from |x| to the next float64 above it.
func ulpOf(x float64) float64 {
	x = math.Abs(x)

	return math.Nextafter(x, math.Inf(1)) - x
}

func TestSinCosAccuracy(t *testing.T) {
	t.Parallel()

	ref := newTrigReference()

	var (
		worstUlp, worstUlpHuge uint64
		worstPerRadian         float64
		worstHuge              float64
		nearZero               int
	)

	check := func(name string, x, got float64, exact *big.Float) {
		want := nearest(exact)
		d, abs := ulps(got, want), absError(got, exact)

		if math.Abs(x) >= reductionSwitch {
			// From the switch on: an absolute error, whatever the size of the result.
			worstHuge = max(worstHuge, abs)
			require.LessOrEqual(t, abs, hugeAngleError, "%s(%v) = %v, correctly rounded is %v", name, x, got, want)

			if math.Abs(want) >= 0.5 {
				worstUlpHuge = max(worstUlpHuge, d)
				require.LessOrEqual(t, d, uint64(2), "%s(%v) = %v, correctly rounded is %v", name, x, got, want)
			}

			return
		}

		if d <= 1 {
			worstUlp = max(worstUlp, d)

			return
		}

		// More than 1 ulp off: only next to a zero of the function, and by no more than the
		// reduction adds to the polynomial's own ulp.
		nearZero++
		worstPerRadian = max(worstPerRadian, abs/math.Abs(x))

		require.Less(t, math.Abs(want), math.Abs(x)*nearZeroPerRadian,
			"%s(%v) = %v is %d ulp off, and not next to a zero", name, x, got, d)
		require.LessOrEqual(t, abs, 1.5*ulpOf(want)+math.Abs(x)*reducedErrorPerRadian,
			"%s(%v) = %v, correctly rounded is %v: %d ulp", name, x, got, want, d)
	}

	for _, x := range angleInputs(trigRandom) {
		sin, cos := detmath.Sin(x), detmath.Cos(x)
		requireCanonicalf(t, sin, "Sin(%v)", x)
		requireCanonicalf(t, cos, "Cos(%v)", x)

		if !finite(x) {
			require.True(t, math.IsNaN(sin) && math.IsNaN(cos), "Sin(%v) = %v, Cos = %v", x, sin, cos)

			continue
		}

		exactSin, exactCos := ref.sinCos(x)
		check("Sin", x, sin, exactSin)
		check("Cos", x, cos, exactCos)
	}

	t.Logf("Sin, Cos below 2^29: at most %d ulp from the correctly rounded value, except %d results next to a zero, "+
		"off by at most |x| * %.3g", worstUlp, nearZero, worstPerRadian)
	t.Logf("Sin, Cos from 2^29: at most %.3g from the true value, and %d ulp where the result is above 0.5",
		worstHuge, worstUlpHuge)
}

func TestTanAccuracy(t *testing.T) {
	t.Parallel()

	ref := newTrigReference()

	var (
		worstUlp, worstUlpHuge uint64
		beyondTwoUlp           int
		worstAngle             float64
		worstHuge              float64
	)

	for _, x := range angleInputs(trigRandom) {
		got := detmath.Tan(x)
		requireCanonicalf(t, got, "Tan(%v)", x)

		if !finite(x) {
			require.True(t, math.IsNaN(got), "Tan(%v) = %v", x, got)

			continue
		}

		exact := ref.tan(x)
		want := nearest(exact)
		d, abs := ulps(got, want), absError(got, exact)

		if d <= 2 {
			if math.Abs(x) < reductionSwitch {
				worstUlp = max(worstUlp, d)
			}

			continue
		}

		// More than 2 ulp off. An error e in the reduced angle moves the tangent by e (1 + tan²),
		// on top of the 2 ulp of the evaluation.
		slope := 1 + want*want
		angle := (abs - 2.5*ulpOf(want)) / slope

		if math.Abs(x) >= reductionSwitch {
			worstHuge = max(worstHuge, angle)
			worstUlpHuge = max(worstUlpHuge, d)

			require.LessOrEqual(t, angle, hugeAngleError, "Tan(%v) = %v, correctly rounded is %v", x, got, want)

			continue
		}

		beyondTwoUlp++
		worstAngle = max(worstAngle, angle)
		require.LessOrEqual(t, angle, math.Abs(x)*reducedErrorPerRadian+tanCutoffError,
			"Tan(%v) = %v, correctly rounded is %v: %d ulp", x, got, want, d)
	}

	t.Logf("Tan below 2^29: at most %d ulp from the correctly rounded value, except %d results next to a zero or a "+
		"pole, where the reduced angle is off by at most %.3g", worstUlp, beyondTwoUlp, worstAngle)
	t.Logf("Tan from 2^29: the reduced angle is off by at most %.3g; the worst result is %d ulp off",
		worstHuge, worstUlpHuge)
}

func TestAtanAccuracy(t *testing.T) {
	t.Parallel()

	ref := newTrigReference()

	var worst uint64

	for _, x := range atanInputs(trigRandom) {
		got := detmath.Atan(x)
		requireCanonicalf(t, got, "Atan(%v)", x)

		switch {
		case math.IsNaN(x):
			require.True(t, math.IsNaN(got), "Atan(%v) = %v", x, got)
		case math.IsInf(x, 0):
			require.Equal(t, bitsOf(math.Copysign(math.Pi/2, x)), bitsOf(got), "Atan(%v) = %v", x, got)
		default:
			want := nearest(ref.atan(bigFloat(x)))
			d := ulps(got, want)
			worst = max(worst, d)
			require.LessOrEqual(t, d, uint64(1), "Atan(%v) = %v, correctly rounded is %v", x, got, want)
			require.Equal(t, math.Signbit(x), math.Signbit(got), "Atan(%v) = %v has the wrong sign", x, got)
		}
	}

	t.Logf("Atan: at most %d ulp from the correctly rounded value", worst)
}

func TestAtan2Accuracy(t *testing.T) {
	t.Parallel()

	ref := newTrigReference()

	var (
		worst      uint64
		underflows int
	)

	check := func(y, x float64) {
		got := detmath.Atan2(y, x)
		requireCanonicalf(t, got, "Atan2(%v, %v)", y, x)

		if math.IsNaN(y) || math.IsNaN(x) {
			require.True(t, math.IsNaN(got), "Atan2(%v, %v) = %v", y, x, got)

			return
		}

		require.LessOrEqual(t, math.Abs(got), math.Pi, "Atan2(%v, %v) = %v is outside [-pi, pi]", y, x, got)

		// Zeros and infinities are special cases with exact answers: TestTrigSpecialValues.
		if !finite(y, x) || y == 0 || x == 0 {
			return
		}

		// The one place where the result is on the wrong side of the cut along the negative x
		// axis: y/x underflows to +0, and the angle comes out as +pi instead of just above -pi.
		// The two are the same direction. Package math does the same.
		if x < 0 && y < 0 && y/x == 0 {
			underflows++

			require.Equal(t, bitsOf(math.Pi), bitsOf(got), "Atan2(%v, %v) = %v", y, x, got)

			return
		}

		want := nearest(ref.atan2(y, x))
		d := ulps(got, want)
		worst = max(worst, d)
		require.LessOrEqual(t, d, uint64(1), "Atan2(%v, %v) = %v, correctly rounded is %v", y, x, got, want)
	}

	for _, p := range pairInputs(trigRandom) {
		check(p[0], p[1])
	}

	// Every direction, finely: points on a circle of radius 3.
	const directions = 4000

	for k := range directions {
		sin, cos := detmath.Sincos(float64(k) * (2 * math.Pi / directions))
		check(float64(3*sin), float64(3*cos))
	}

	t.Logf("Atan2: at most %d ulp from the correctly rounded value; %d pairs below the negative x axis whose "+
		"slope underflows give +pi", worst, underflows)
}

// TestTrigSpecialValues pins the special cases, which are the ones of package math with the
// canonical NaN in place of math's.
func TestTrigSpecialValues(t *testing.T) {
	t.Parallel()

	inf, negInf, nan := math.Inf(1), math.Inf(-1), math.NaN()
	negZero := math.Copysign(0, -1)
	canonical := detmath.NaN()

	same := func(want, got float64, what string) {
		t.Helper()
		assert.Equal(t, bitsOf(want), bitsOf(got), "%s = %v, want %v", what, got, want)
	}

	for _, x := range []float64{inf, negInf, nan, math.Float64frombits(negativeNaN), math.Float64frombits(payloadNaN)} {
		same(canonical, detmath.Sin(x), "Sin of an infinity or NaN")
		same(canonical, detmath.Cos(x), "Cos of an infinity or NaN")
		same(canonical, detmath.Tan(x), "Tan of an infinity or NaN")

		sin, cos := detmath.Sincos(x)
		same(canonical, sin, "Sincos of an infinity or NaN")
		same(canonical, cos, "Sincos of an infinity or NaN")
	}

	same(0, detmath.Sin(0), "Sin(0)")
	same(negZero, detmath.Sin(negZero), "Sin(-0)")
	same(1, detmath.Cos(0), "Cos(0)")
	same(1, detmath.Cos(negZero), "Cos(-0)")
	same(0, detmath.Tan(0), "Tan(0)")
	same(negZero, detmath.Tan(negZero), "Tan(-0)")

	sin, cos := detmath.Sincos(negZero)
	same(negZero, sin, "Sincos(-0) sine")
	same(1, cos, "Sincos(-0) cosine")

	// A subnormal is its own sine and tangent.
	same(math.SmallestNonzeroFloat64, detmath.Sin(math.SmallestNonzeroFloat64), "Sin(5e-324)")
	same(-math.SmallestNonzeroFloat64, detmath.Tan(-math.SmallestNonzeroFloat64), "Tan(-5e-324)")
	same(1, detmath.Cos(math.SmallestNonzeroFloat64), "Cos(5e-324)")

	// Values next to a zero and at huge arguments, as the unfused standard library computes
	// them, with the correctly rounded value where it is another one.
	same(1.2246467991473515e-16, detmath.Sin(math.Pi), "Sin(pi)")        // 1.2246467991473532e-16
	same(6.123233995736757e-17, detmath.Cos(math.Pi/2), "Cos(pi/2)")     // 6.123233995736766e-17
	same(1.6331239353195392e+16, detmath.Tan(math.Pi/2), "Tan(pi/2)")    // 1.633123935319537e+16
	same(-0.8522008497671889, detmath.Sin(1e22), "Sin(1e22)")            // -0.8522008497671888
	same(0.5232147853951389, detmath.Cos(1e22), "Cos(1e22)")             // 0.523214785395139
	same(0.004961954789184084, detmath.Sin(math.MaxFloat64), "Sin(max)") // 0.004961954789184062
	same(-0.9999876894265599, detmath.Cos(math.MaxFloat64), "Cos(max)")
	same(0.0009999998333333417, detmath.Sin(0.001), "Sin(0.001)")

	// Atan.
	same(0, detmath.Atan(0), "Atan(0)")
	same(negZero, detmath.Atan(negZero), "Atan(-0)")
	same(math.Pi/2, detmath.Atan(inf), "Atan(+Inf)")
	same(-math.Pi/2, detmath.Atan(negInf), "Atan(-Inf)")
	same(canonical, detmath.Atan(nan), "Atan(NaN)")
	same(math.Pi/4, detmath.Atan(1), "Atan(1)")
	same(math.SmallestNonzeroFloat64, detmath.Atan(math.SmallestNonzeroFloat64), "Atan(5e-324)")

	// Atan2, in the order of its comment.
	const (
		pi          = math.Pi
		halfPi      = math.Pi / 2
		quarterPi   = math.Pi / 4
		threeFourth = 3 * math.Pi / 4
	)

	for _, v := range []float64{0, negZero, 1, -1, inf, negInf, nan} {
		same(canonical, detmath.Atan2(v, nan), "Atan2(y, NaN)")
		same(canonical, detmath.Atan2(nan, v), "Atan2(NaN, x)")
	}

	for _, x := range []float64{0, 1, math.MaxFloat64, inf} {
		same(0, detmath.Atan2(0, x), "Atan2(+0, x>=0)")
		same(negZero, detmath.Atan2(negZero, x), "Atan2(-0, x>=0)")
	}

	for _, x := range []float64{negZero, -1, -math.MaxFloat64, negInf} {
		same(pi, detmath.Atan2(0, x), "Atan2(+0, x<=-0)")
		same(-pi, detmath.Atan2(negZero, x), "Atan2(-0, x<=-0)")
	}

	for _, zero := range []float64{0, negZero} {
		same(halfPi, detmath.Atan2(1, zero), "Atan2(y>0, 0)")
		same(halfPi, detmath.Atan2(inf, zero), "Atan2(+Inf, 0)")
		same(-halfPi, detmath.Atan2(-1, zero), "Atan2(y<0, 0)")
		same(-halfPi, detmath.Atan2(negInf, zero), "Atan2(-Inf, 0)")
	}

	same(quarterPi, detmath.Atan2(inf, inf), "Atan2(+Inf, +Inf)")
	same(-quarterPi, detmath.Atan2(negInf, inf), "Atan2(-Inf, +Inf)")
	same(threeFourth, detmath.Atan2(inf, negInf), "Atan2(+Inf, -Inf)")
	same(-threeFourth, detmath.Atan2(negInf, negInf), "Atan2(-Inf, -Inf)")
	same(0, detmath.Atan2(1, inf), "Atan2(y>0, +Inf)")
	same(negZero, detmath.Atan2(-1, inf), "Atan2(y<0, +Inf)")
	same(pi, detmath.Atan2(1, negInf), "Atan2(y>0, -Inf)")
	same(-pi, detmath.Atan2(-1, negInf), "Atan2(y<0, -Inf)")
	same(halfPi, detmath.Atan2(inf, 1), "Atan2(+Inf, x)")
	same(halfPi, detmath.Atan2(inf, -1), "Atan2(+Inf, x<0)")
	same(-halfPi, detmath.Atan2(negInf, 1), "Atan2(-Inf, x)")
	same(-halfPi, detmath.Atan2(negInf, -1), "Atan2(-Inf, x<0)")

	// Ordinary directions.
	same(quarterPi, detmath.Atan2(1, 1), "Atan2(1, 1)")
	same(threeFourth, detmath.Atan2(1, -1), "Atan2(1, -1)")
	same(-threeFourth, detmath.Atan2(-1, -1), "Atan2(-1, -1)")
	same(-quarterPi, detmath.Atan2(-1, 1), "Atan2(-1, 1)")

	// The slope underflows to +0 below the negative x axis: +pi, the same direction as -pi.
	same(pi, detmath.Atan2(-math.SmallestNonzeroFloat64, -3), "Atan2(-5e-324, -3)")
}

// TestTrigReference checks the references themselves against values known to fifty digits and
// against each other: the sine and cosine come from a Taylor series after a reduction by a pi
// from Machin's formula, the arctangent from a different series after eight halvings.
func TestTrigReference(t *testing.T) {
	t.Parallel()

	ref := newTrigReference()

	known := func(digits string) *big.Float {
		value, _, err := big.ParseFloat(digits, 10, refPrec, big.ToNearestEven)
		require.NoError(t, err)

		return value
	}

	closeTo := func(want, got *big.Float, tolerance float64, what string) {
		t.Helper()

		diff := new(big.Float).SetPrec(refPrec).Sub(want, got)
		magnitude, _ := diff.Abs(diff).Float64()
		assert.LessOrEqual(t, magnitude, tolerance, "%s = %s, want %s", what, got.Text('g', 55), want.Text('g', 55))
	}

	const digits50 = 1e-49

	closeTo(known("3.14159265358979323846264338327950288419716939937510"), ref.pi, digits50, "pi")

	sin, cos := ref.sinCos(1)
	closeTo(known("0.84147098480789650665250232163029899962256306079837"), sin, digits50, "sin(1)")
	closeTo(known("0.54030230586813971740093660744297660373231042061792"), cos, digits50, "cos(1)")

	// The classic test of argument reduction: 1e22 is exactly a float64, and 73 bits of pi are
	// gone before the first bit of the answer.
	sin, _ = ref.sinCos(1e22)
	closeTo(known("-0.85220084976718880177270589375302936826176215041004"), sin, digits50, "sin(1e22)")

	half := ref.atan(big.NewFloat(0.5))
	closeTo(known("0.46364760900080611621425623146121440202853705428612"), half, digits50, "atan(1/2)")

	quarterPi := new(big.Float).SetPrec(refPrec).Quo(ref.pi, big.NewFloat(4))
	closeTo(quarterPi, ref.atan(big.NewFloat(1)), 1e-90, "atan(1)")

	// The two families agree: sin² + cos² is 1 at any size of argument, and the arctangent
	// undoes the tangent.
	for _, x := range []float64{1e22, math.MaxFloat64, -3e150, 1 << 29, 0.5} {
		sin, cos = ref.sinCos(x)
		sum := new(big.Float).SetPrec(refPrec).Mul(sin, sin)
		sum.Add(sum, new(big.Float).SetPrec(refPrec).Mul(cos, cos))
		closeTo(big.NewFloat(1), sum, 1e-90, "sin² + cos²")
	}

	for _, x := range []float64{0.001, 0.5, 1, 1.5} {
		closeTo(bigFloat(x), ref.atan(ref.tan(x)), 1e-90, "atan(tan(x))")
	}

	threeQuarters := new(big.Float).SetPrec(refPrec).Mul(big.NewFloat(0.75), ref.pi)
	closeTo(threeQuarters, ref.atan2(1, -1), 1e-90, "atan2(1, -1)")
	closeTo(threeQuarters.Neg(threeQuarters), ref.atan2(-1, -1), 1e-90, "atan2(-1, -1)")
}
