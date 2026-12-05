// The algorithms and constants in this file are from the Go standard library (math/exp.go,
// math/log.go, math/frexp.go, math/ldexp.go), Copyright 2009 The Go Authors, BSD-style license;
// see LICENSE in this directory. The Go code is in turn a simplified version of FreeBSD's
// /usr/src/lib/msun/src/e_exp.c and e_log.c, which came with this notice:
//
// ====================================================
// Copyright (C) 1993, 2004 by Sun Microsystems, Inc. All rights reserved.
//
// Developed at SunPro, a Sun Microsystems, Inc. business.
// Permission to use, copy, modify, and distribute this
// software is freely granted, provided that this notice
// is preserved.
// ====================================================
//
// Changes from the standard library: every product that feeds an add or a subtract is explicitly
// rounded so the compiler cannot fuse it, NaN results are the canonical NaN, and the
// float-to-integer conversion goes through ToInt64.

package detmath

import "math"

const (
	// ln2Hi + ln2Lo is ln 2; k*ln2Hi is exact for |k| < 2000.
	ln2Hi = 6.93147180369123816490e-01 // 0x3FE62E42FEE00000
	ln2Lo = 1.90821492927058770002e-10 // 0x3DEA39EF35793C76

	mantissaBits = 52
	exponentMask = 0x7FF
	exponentBias = 1023
)

// Exp returns e**x.
//
// It is within 1 ulp of the correctly rounded value, and within 2 ulp of [math.Exp] wherever
// [math.Exp] is right. On every target it returns what the pure-Go exponential of the standard
// library returns when nothing is fused; [math.Exp] itself runs assembly on amd64 and arm64.
//
// It is not within 2 ulp of [math.Exp] on amd64 for x between 709.44 and 709.78: there the result
// still fits a float64 and Exp returns it, while [math.Exp] on amd64 already returns +Inf.
//
// Special cases: Exp(+Inf) is +Inf, Exp(-Inf) is 0, Exp(NaN) is [NaN]. Results too large for a
// float64 (x above 709.78) are +Inf and results too small (x below -745.13) are 0.
func Exp(x float64) float64 {
	const (
		log2e     = 1.44269504088896338700e+00
		overflow  = 7.09782712893383973096e+02
		underflow = -7.45133219101941108420e+02
		nearZero  = 1.0 / (1 << 28)
	)

	x = float64(x)

	switch {
	case math.IsNaN(x):
		return NaN()
	case x > overflow: // also +Inf
		return math.Inf(1)
	case x < underflow: // also -Inf
		return 0
	case -nearZero < x && x < nearZero:
		return 1 + x
	}

	// Reduce: x = k*ln2 + r with |r| <= ln2/2, where r is kept as hi - lo for extra precision.
	var k int64

	switch {
	case x < 0:
		k = ToInt64(float64(log2e*x) - 0.5)
	case x > 0:
		k = ToInt64(float64(log2e*x) + 0.5)
	}

	hi := x - float64(float64(k)*ln2Hi)
	lo := float64(float64(k) * ln2Lo)

	return expMulti(hi, lo, int(k))
}

// expMulti returns e**r × 2**k where r = hi - lo and |r| <= ln2/2.
func expMulti(hi, lo float64, k int) float64 {
	const (
		p1 = 1.66666666666666657415e-01  // 0x3FC5555555555555
		p2 = -2.77777777770155933842e-03 // 0xBF66C16C16BEBD93
		p3 = 6.61375632143793436117e-05  // 0x3F11566AAF25DE2C
		p4 = -1.65339022054652515390e-06 // 0xBEBBBD41C5D26BF1
		p5 = 4.13813679705723846039e-08  // 0x3E66376972BEA4D0
	)

	r := hi - lo
	t := float64(r * r)
	poly := p1 + float64(t*(p2+float64(t*(p3+float64(t*(p4+float64(t*p5)))))))
	c := r - float64(t*poly)
	y := 1 - ((lo - float64(r*c)/(2-c)) - hi)

	return ldexp(y, k)
}

// Log returns the natural logarithm of x.
//
// It is within 1 ulp of the correctly rounded value and within 1 ulp of [math.Log]. On every
// target it returns what the pure-Go logarithm of the standard library returns when nothing is
// fused, which is also bit for bit what [math.Log] returns on amd64.
//
// The one exception is a subnormal x on amd64, where [math.Log] is wrong (it returns -709.09 for
// the smallest subnormal, whose logarithm is -744.44) and Log is right.
//
// Special cases: Log(+Inf) is +Inf, Log(0) is -Inf, and Log of a negative number or of NaN is
// [NaN].
func Log(x float64) float64 {
	const (
		l1 = 6.666666666666735130e-01 // 0x3FE5555555555593
		l2 = 3.999999999940941908e-01 // 0x3FD999999997FA04
		l3 = 2.857142874366239149e-01 // 0x3FD2492494229359
		l4 = 2.222219843214978396e-01 // 0x3FCC71C51D8E78AF
		l5 = 1.818357216161805012e-01 // 0x3FC7466496CB03DE
		l6 = 1.531383769920937332e-01 // 0x3FC39A09D078C69F
		l7 = 1.479819860511658591e-01 // 0x3FC2F112DF3E5244
	)

	x = float64(x)

	switch {
	case math.IsNaN(x) || x < 0:
		return NaN()
	case math.IsInf(x, 1):
		return x
	case x == 0:
		return math.Inf(-1)
	}

	// Reduce: x = 2**k × (1+f) with sqrt(2)/2 < 1+f < sqrt(2).
	f1, ki := frexp(x)
	if f1 < math.Sqrt2/2 {
		f1 *= 2
		ki--
	}

	f := f1 - 1
	k := float64(ki)

	// log(1+f) = f - (hfsq - s*(hfsq+R)), where s = f/(2+f), hfsq = f*f/2 and R is a polynomial
	// in s*s.
	s := f / (2 + f)
	s2 := float64(s * s)
	s4 := float64(s2 * s2)
	t1 := float64(s2 * (l1 + float64(s4*(l3+float64(s4*(l5+float64(s4*l7)))))))
	t2 := float64(s4 * (l2 + float64(s4*(l4+float64(s4*l6)))))
	r := t1 + t2
	hfsq := float64(0.5 * f * f)

	return float64(k*ln2Hi) - ((hfsq - (float64(s*(hfsq+r)) + float64(k*ln2Lo))) - f)
}

// frexp splits a finite, non-zero f into a fraction in [0.5, 1) and a power of two, with
// f == frac × 2**exp.
func frexp(f float64) (float64, int) {
	f, exp := normalize(f)
	bits := math.Float64bits(f)
	exp += int(bits>>mantissaBits&exponentMask) - exponentBias + 1
	bits &^= exponentMask << mantissaBits
	bits |= (exponentBias - 1) << mantissaBits

	return math.Float64frombits(bits), exp
}

// ldexp returns frac × 2**exp for a finite, non-zero frac. The one rounding it can perform is the
// single multiply that produces a subnormal result.
func ldexp(frac float64, exp int) float64 {
	frac, e := normalize(frac)
	exp += e

	bits := math.Float64bits(frac)
	exp += int(bits>>mantissaBits&exponentMask) - exponentBias

	switch {
	case exp < -1075:
		return math.Copysign(0, frac) // underflow
	case exp > exponentBias:
		return math.Copysign(math.Inf(1), frac) // overflow
	}

	scale := 1.0

	if exp < -1022 { // subnormal result: build it 2**53 too large, then scale down
		exp += 53
		scale = 1.0 / (1 << 53)
	}

	bits &^= exponentMask << mantissaBits
	bits |= uint64(exp+exponentBias) << mantissaBits //nolint:gosec // G115: 1 <= exp+bias <= 2046 here

	return float64(scale * math.Float64frombits(bits))
}

// normalize returns a normal y and an exponent with x == y × 2**exp, for a finite, non-zero x.
func normalize(x float64) (float64, int) {
	const smallestNormal = 2.2250738585072014e-308 // 2**-1022

	if math.Abs(x) < smallestNormal {
		return float64(x * (1 << mantissaBits)), -mantissaBits
	}

	return x, 0
}
