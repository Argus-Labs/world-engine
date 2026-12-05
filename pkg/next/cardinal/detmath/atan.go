// The algorithms and constants in this file are from the Go standard library (math/atan.go,
// math/atan2.go), Copyright 2009 The Go Authors, BSD-style license; see LICENSE in this directory.
// The Go code is in turn a version of atan.c of the Cephes Math Library, which came with this
// notice:
//
//	Cephes Math Library Release 2.8:  June, 2000
//	Copyright 1984, 1987, 1989, 1992, 2000 by Stephen L. Moshier
//
//	The readme file at http://netlib.sandia.gov/cephes/ says:
//	   Some software in this archive may be from the book _Methods and
//	Programs for Mathematical Functions_ (Prentice-Hall or Simon & Schuster
//	International, 1989) or from the Cephes Mathematical Library, a
//	commercial product. In either event, it is copyrighted by the author.
//	What you see here may be used freely but it comes with no support or
//	guarantee.
//
//	  The two known misprints in the book are repaired here in the
//	source listings for the gamma function and the incomplete beta
//	integral.
//
//	  Stephen L. Moshier
//	  moshier@na-net.ornl.gov
//
// Changes from the standard library: every product that feeds an add or a subtract is explicitly
// rounded so the compiler cannot fuse it, arguments are rounded on entry, and NaN results are the
// canonical NaN.

package detmath

import "math"

// Atan returns the arctangent of x, in radians, in [-pi/2, pi/2].
//
// It returns what the pure-Go arctangent of the standard library returns when nothing is fused.
// On amd64 built without GOAMD64=v3 that is bit for bit what [math.Atan] returns. The tests
// measure at most 1 ulp from the correctly rounded value.
//
// Special cases: Atan(±0) is ±0, Atan(±Inf) is ±pi/2, and Atan(NaN) is [NaN].
func Atan(x float64) float64 {
	x = float64(x)

	switch {
	case math.IsNaN(x):
		return NaN()
	case x == 0:
		return x
	case x > 0:
		return atanPositive(x)
	default:
		return -atanPositive(-x)
	}
}

// Atan2 returns the angle of the point (x, y) in radians, in [-pi, pi]: the arctangent of y/x,
// with the signs of the two deciding the quadrant.
//
// It returns what the pure-Go function of the standard library returns when nothing is fused.
// On amd64 built without GOAMD64=v3 that is bit for bit what [math.Atan2] returns. The tests
// measure at most 1 ulp from the correctly rounded value.
//
// One result is on the other side of the cut along the negative x axis, as it is in
// [math.Atan2]: for a point just below that axis, so close to it that y/x underflows to zero
// (Atan2(-1e-300, -1e300)), the angle is +pi where the true angle is just above -pi. The two are
// the same direction.
//
// Special cases, in order, as [math.Atan2] has them:
//
//	Atan2(y, NaN) = NaN
//	Atan2(NaN, x) = NaN
//	Atan2(+0, x>=0) = +0
//	Atan2(-0, x>=0) = -0
//	Atan2(+0, x<=-0) = +pi
//	Atan2(-0, x<=-0) = -pi
//	Atan2(y>0, 0) = +pi/2
//	Atan2(y<0, 0) = -pi/2
//	Atan2(+Inf, +Inf) = +pi/4
//	Atan2(-Inf, +Inf) = -pi/4
//	Atan2(+Inf, -Inf) = 3pi/4
//	Atan2(-Inf, -Inf) = -3pi/4
//	Atan2(y, +Inf) = 0
//	Atan2(y>0, -Inf) = +pi
//	Atan2(y<0, -Inf) = -pi
//	Atan2(+Inf, x) = +pi/2
//	Atan2(-Inf, x) = -pi/2
//
// Every NaN it returns is [NaN].
func Atan2(y, x float64) float64 {
	y, x = float64(y), float64(x)

	switch {
	case math.IsNaN(y) || math.IsNaN(x):
		return NaN()
	case y == 0:
		if x >= 0 && !math.Signbit(x) {
			return math.Copysign(0, y)
		}

		return math.Copysign(math.Pi, y)
	case x == 0:
		return math.Copysign(math.Pi/2, y)
	case math.IsInf(x, 1):
		if math.IsInf(y, 0) {
			return math.Copysign(math.Pi/4, y)
		}

		return math.Copysign(0, y)
	case math.IsInf(x, -1):
		if math.IsInf(y, 0) {
			return math.Copysign(3*math.Pi/4, y)
		}

		return math.Copysign(math.Pi, y)
	case math.IsInf(y, 0):
		return math.Copysign(math.Pi/2, y)
	}

	// Take the arctangent of the slope and determine the quadrant.
	q := Atan(y / x)

	switch {
	case x >= 0:
		return q
	case q <= 0:
		return q + math.Pi
	default:
		return q - math.Pi
	}
}

// atanPositive reduces a positive argument to the range [0, 0.66] and calls atanSeries.
func atanPositive(x float64) float64 {
	const (
		moreBits = 6.123233995736765886130e-17 // pi/2 is math.Pi/2 + moreBits
		tan3Pi8  = 2.41421356237309504880      // tan(3 pi/8)
		direct   = 0.66
	)

	switch {
	case x <= direct:
		return atanSeries(x)
	case x > tan3Pi8:
		return math.Pi/2 - atanSeries(1/x) + moreBits
	default:
		return math.Pi/4 + atanSeries((x-1)/(x+1)) + 0.5*moreBits
	}
}

// atanSeries returns the arctangent of x for x in [0, 0.66], as x + x³ P(x²)/Q(x²).
func atanSeries(x float64) float64 {
	const (
		p0 = -8.750608600031904122785e-01
		p1 = -1.615753718733365076637e+01
		p2 = -7.500855792314704667340e+01
		p3 = -1.228866684490136173410e+02
		p4 = -6.485021904942025371773e+01
		q0 = +2.485846490142306297962e+01
		q1 = +1.650270098316988542046e+02
		q2 = +4.328810604912902668951e+02
		q3 = +4.853903996359136964868e+02
		q4 = +1.945506571482613964425e+02
	)

	z := float64(x * x)

	p := float64(p0*z) + p1
	p = float64(p*z) + p2
	p = float64(p*z) + p3
	p = float64(p*z) + p4

	q := float64((z+q0)*z) + q1
	q = float64(q*z) + q2
	q = float64(q*z) + q3
	q = float64(q*z) + q4

	z = z * p / q

	return float64(x*z) + x
}
