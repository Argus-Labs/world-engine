// The algorithms and constants in this file are from the Go standard library (math/sin.go,
// math/sincos.go, math/tan.go), Copyright 2009-2011 The Go Authors, BSD-style license; see LICENSE
// in this directory. The Go code is in turn a simplified version of sin.c, cos.c and tan.c of the
// Cephes Math Library, which came with this notice:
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
// rounded so the compiler cannot fuse it, arguments are rounded on entry, NaN results are the
// canonical NaN, and the float-to-integer conversion goes through ToUint64.

package detmath

import "math"

const (
	// pi4A + pi4B + pi4C is pi/4 split into three parts. The first two end in 30 and 32 zero
	// bits, so their products with an integer below 2^30 are exact.
	pi4A = 7.85398125648498535156e-1  // 0x3fe921fb40000000
	pi4B = 3.77489470793079817668e-8  // 0x3e64442d00000000
	pi4C = 2.69515142907905952645e-15 // 0x3ce8469898cc5170

	fourOverPi = 4 / math.Pi

	// reduceThreshold is where the three-part reduction stops being exact: from here on the
	// octant number has 30 significant bits or more, and the Payne-Hanek reduction takes over.
	reduceThreshold = 1 << 29
)

// Sin returns the sine of x radians.
//
// It returns what the pure-Go sine of the standard library returns when nothing is fused. On
// amd64 built without GOAMD64=v3 that is bit for bit what [math.Sin] returns, so replacing one
// with the other changes no result there.
//
// Against the correctly rounded value, as the tests measure it:
//
//   - For |x| below 2^29 it is within 1 ulp, except next to a multiple of pi, where the sine is
//     smaller than |x| × 1e-14. There the argument reduction adds an error of up to |x| × 5e-31,
//     which is many ulp of so small a number. Sin(math.Pi) is 1.2246467991473515e-16, and the
//     true value ends in 532.
//   - From 2^29 on the reduction keeps 53 bits of the angle within its octant, so the result is
//     within 3e-16 of the true sine: 2 ulp for a result above 0.5, and no closer for a result
//     near zero. Sin(1e22) is 1 ulp off; Sin(math.MaxFloat64) is 0.004961954789184084, 2.2e-17
//     above the true value.
//
// Special cases: Sin(±0) is ±0, and Sin of NaN or of an infinity is [NaN].
func Sin(x float64) float64 {
	x = float64(x)

	switch {
	case math.IsNaN(x) || math.IsInf(x, 0):
		return NaN()
	case x == 0:
		return x
	}

	// Make the argument positive, but save the sign.
	negative := x < 0
	if negative {
		x = -x
	}

	j, z := reduce(x)

	// Reflect in the x axis.
	if j > 3 {
		negative = !negative
		j -= 4
	}

	zz := float64(z * z)

	var y float64
	if j == 1 || j == 2 {
		y = cosPoly(zz)
	} else {
		y = sinPoly(z, zz)
	}

	if negative {
		y = -y
	}

	return y
}

// Cos returns the cosine of x radians.
//
// It returns what the pure-Go cosine of the standard library returns when nothing is fused. On
// amd64 built without GOAMD64=v3 that is bit for bit what [math.Cos] returns.
//
// It is as accurate as [Sin], with the same two regimes: within 1 ulp of the correctly rounded
// value for |x| below 2^29, except next to an odd multiple of pi/2, where the reduction adds an
// error of up to |x| × 5e-31; and within 3e-16 of the true cosine from 2^29 on.
//
// Special cases: Cos of NaN or of an infinity is [NaN].
func Cos(x float64) float64 {
	x = float64(x)

	if math.IsNaN(x) || math.IsInf(x, 0) {
		return NaN()
	}

	j, z := reduce(math.Abs(x))

	negative := false

	if j > 3 {
		j -= 4
		negative = !negative
	}

	if j > 1 {
		negative = !negative
	}

	zz := float64(z * z)

	var y float64
	if j == 1 || j == 2 {
		y = sinPoly(z, zz)
	} else {
		y = cosPoly(zz)
	}

	if negative {
		y = -y
	}

	return y
}

// Sincos returns Sin(x) and Cos(x), the same bits the two functions return, for the price of one
// argument reduction.
//
// Special cases: Sincos(±0) is ±0 and 1, and Sincos of NaN or of an infinity is [NaN] twice.
func Sincos(x float64) (float64, float64) {
	x = float64(x)

	switch {
	case math.IsNaN(x) || math.IsInf(x, 0):
		return NaN(), NaN()
	case x == 0:
		return x, 1
	}

	sinNegative, cosNegative := false, false

	if x < 0 {
		x = -x
		sinNegative = true
	}

	j, z := reduce(x)

	// Reflect in the x axis.
	if j > 3 {
		j -= 4
		sinNegative, cosNegative = !sinNegative, !cosNegative
	}

	if j > 1 {
		cosNegative = !cosNegative
	}

	zz := float64(z * z)
	sin, cos := sinPoly(z, zz), cosPoly(zz)

	if j == 1 || j == 2 {
		sin, cos = cos, sin
	}

	if sinNegative {
		sin = -sin
	}

	if cosNegative {
		cos = -cos
	}

	return sin, cos
}

// Tan returns the tangent of x radians.
//
// It returns what the pure-Go tangent of the standard library returns when nothing is fused. On
// amd64 built without GOAMD64=v3 that is bit for bit what [math.Tan] returns.
//
// Against the correctly rounded value, as the tests measure it:
//
//   - For |x| below 2^29 it is within 2 ulp, except next to a multiple of pi/2, where the
//     tangent crosses zero or has a pole. There the argument reduction adds to that: the reduced
//     angle is off by up to |x| × 5e-31, which the tangent magnifies by 1 + tan². Tan(math.Pi/2)
//     is 1.6331239353195392e+16, 11 ulp from the true value.
//   - From 2^29 on the reduced angle is off by up to 3e-16, magnified the same way.
//
// Special cases: Tan(±0) is ±0, and Tan of NaN or of an infinity is [NaN].
func Tan(x float64) float64 {
	const (
		p0 = -1.30936939181383777646e4 // 0xc0c992d8d24f3f38
		p1 = 1.15351664838587416140e6  // 0x413199eca5fc9ddd
		p2 = -1.79565251976484877988e7 // 0xc1711fead3299176
		q1 = 1.36812963470692954678e4  // 0x40cab8a5eeb36572
		q2 = -1.32089234440210967447e6 // 0xc13427bc582abc96
		q3 = 2.50083801823357915839e7  // 0x4177d98fc2ead8ef
		q4 = -5.38695755929454629881e7 // 0xc189afe03cbe5a31

		// Below this square the tangent is its argument to the last bit.
		tiny = 1e-14
	)

	x = float64(x)

	switch {
	case math.IsNaN(x) || math.IsInf(x, 0):
		return NaN()
	case x == 0:
		return x
	}

	// Make the argument positive, but save the sign.
	negative := x < 0
	if negative {
		x = -x
	}

	j, z := reduce(x)
	zz := float64(z * z)
	y := z

	if zz > tiny {
		p := float64(float64(float64(p0*zz)+p1)*zz) + p2
		q := float64((zz+q1)*zz) + q2
		q = float64(q*zz) + q3
		q = float64(q*zz) + q4
		y = z + float64(z*(float64(zz*p)/q))
	}

	// In the second and fourth octant pairs the tangent is minus the cotangent of z.
	if j&2 == 2 {
		y = -1 / y
	}

	if negative {
		y = -y
	}

	return y
}

// reduce splits a positive, finite x into a whole number of octants and a remainder: it returns
// the octant number j modulo 8, rounded up to an even number so that the remainder z, in
// radians, lies in [-pi/4, pi/4]. With x = j*(pi/4) + z, the sine and cosine of x are plus or
// minus the sine or cosine of z.
func reduce(x float64) (uint64, float64) {
	if x >= reduceThreshold {
		return reduceHuge(x)
	}

	// The integer part of x/(pi/4), as an integer for the tests on the phase angle and as a
	// float for the arithmetic. It is below 2^30, so both conversions are exact.
	j := ToUint64(float64(x * fourOverPi))
	y := float64(j)

	// Map zeros to the origin.
	if j&1 == 1 {
		j++
		y++
	}

	// Extended precision modular arithmetic: pi4A and pi4B end in enough zero bits for the first
	// two products to be exact.
	z := ((x - float64(y*pi4A)) - float64(y*pi4B)) - float64(y*pi4C)

	return j & 7, z
}

// sinPoly returns the sine of z for |z| <= pi/4, as z + z³ P(z²). zz is z².
func sinPoly(z, zz float64) float64 {
	const (
		s0 = 1.58962301576546568060e-10 // 0x3de5d8fd1fd19ccd
		s1 = -2.50507477628578072866e-8 // 0xbe5ae5e5a9291f5d
		s2 = 2.75573136213857245213e-6  // 0x3ec71de3567d48a1
		s3 = -1.98412698295895385996e-4 // 0xbf2a01a019bfdf03
		s4 = 8.33333333332211858878e-3  // 0x3f8111111110f7d0
		s5 = -1.66666666666666307295e-1 // 0xbfc5555555555548
	)

	p := float64(s0*zz) + s1
	p = float64(p*zz) + s2
	p = float64(p*zz) + s3
	p = float64(p*zz) + s4
	p = float64(p*zz) + s5

	return z + float64(z*zz*p)
}

// cosPoly returns the cosine of z for |z| <= pi/4, as 1 - z²/2 + z⁴ Q(z²). zz is z².
func cosPoly(zz float64) float64 {
	const (
		c0 = -1.13585365213876817300e-11 // 0xbda8fa49a0861a9b
		c1 = 2.08757008419747316778e-9   // 0x3e21ee9d7b4e3f05
		c2 = -2.75573141792967388112e-7  // 0xbe927e4f7eac4bc6
		c3 = 2.48015872888517045348e-5   // 0x3efa01a019c844f5
		c4 = -1.38888888888730564116e-3  // 0xbf56c16c16c14f91
		c5 = 4.16666666666665929218e-2   // 0x3fa555555555554b
	)

	q := float64(c0*zz) + c1
	q = float64(q*zz) + c2
	q = float64(q*zz) + c3
	q = float64(q*zz) + c4
	q = float64(q*zz) + c5

	return 1.0 - float64(0.5*zz) + float64(zz*zz*q)
}
