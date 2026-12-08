// The algorithm in this file is the integer-exponent path of the Go standard library's math.Pow
// (math/pow.go), Copyright 2009 The Go Authors, BSD-style license; see LICENSE in this directory.
// The exponent is an int instead of a float64, products are explicitly rounded, and NaN results
// are the canonical NaN.

package detmath

import "math"

// PowInt returns x**n for an integer n, by repeated squaring.
//
// It equals [math.Pow](x, float64(n)) bit for bit on every target, for |n| up to 2^53 (past that
// float64(n) is no longer n). [math.Pow] takes the same multiply loop when its exponent is a whole
// number, so replacing [math.Pow](x, float64(n)) with PowInt(x, n) changes no result. A general
// [math.Pow] with a fractional exponent goes through Exp and Log and differs across architectures.
//
// The loop rounds once per multiply and nothing compensates, so the error against the true power
// grows with n, exactly as it does in [math.Pow]: at most |n| ulp from the correctly rounded value
// for |n| up to 70. The worst the tests see is 1 ulp at |n| = 2, 5 ulp at 10 and 43 ulp at 70.
//
// Special cases, in order, as [math.Pow] has them:
//
//	PowInt(x, 0) = 1 for any x, NaN included
//	PowInt(1, n) = 1 for any n
//	PowInt(NaN, n) = NaN
//	PowInt(x, 1) = x
//	PowInt(±0, n) = ±Inf for odd n < 0
//	PowInt(±0, n) = +Inf for even n < 0
//	PowInt(±0, n) = ±0 for odd n > 0
//	PowInt(±0, n) = +0 for even n > 0
//	PowInt(+Inf, n) = +Inf for n > 0, +0 for n < 0
//	PowInt(-Inf, n) = PowInt(-0, -n)
func PowInt(x float64, n int) float64 {
	x = float64(x)
	odd := n&1 == 1

	switch {
	case n == 0 || x == 1:
		return 1
	case math.IsNaN(x):
		return NaN()
	case n == 1:
		return x
	case x == 0:
		return powOfZero(math.Signbit(x) && odd, n < 0)
	case math.IsInf(x, 0):
		// An infinity behaves as the reciprocal of the zero with its sign, raised to -n.
		return powOfZero(x < 0 && odd, n > 0)
	}

	// The magnitude of n as an unsigned integer; for the minimum int this is 2^63.
	bitsLeft := uint64(n) //nolint:gosec // G115: two's-complement reinterpretation, negated below
	if n < 0 {
		bitsLeft = -bitsLeft
	}

	// The answer is acc × 2**accExp. Squaring works on a fraction in [0.5, 1) with the power of
	// two kept apart, so no intermediate overflows or underflows before the result does.
	acc, accExp := 1.0, 0
	base, baseExp := frexp(x)

	for ; bitsLeft != 0; bitsLeft >>= 1 {
		if baseExp < -1<<12 || 1<<12 < baseExp {
			// At least one bit of n is still set, so the result's exponent is at least this far
			// out: ldexp will overflow or underflow. Stop before baseExp overflows the shift.
			accExp += baseExp

			break
		}

		if bitsLeft&1 == 1 {
			acc = float64(acc * base)
			accExp += baseExp
		}

		base = float64(base * base)
		baseExp <<= 1

		if base < 0.5 {
			base += base
			baseExp--
		}
	}

	// A negative exponent inverts the answer; inverting the fraction and negating the exponent
	// keeps a subnormal result from being lost to an overflowing intermediate.
	if n < 0 {
		acc = 1 / acc
		accExp = -accExp
	}

	return ldexp(acc, accExp)
}

// powOfZero returns what a zero raised to a non-zero integer is: an infinity when the exponent is
// negative, a zero when it is positive, and negative only when negative is set.
func powOfZero(negative, exponentNegative bool) float64 {
	result := 0.0
	if exponentNegative {
		result = math.Inf(1)
	}

	if negative {
		return -result
	}

	return result
}
