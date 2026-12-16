// Package fixed is a signed Q32.32 fixed-point number: 32 integer bits, 32 fraction bits, stored
// in an int64.
//
// # Range and resolution
//
// A [Fixed] holds multiples of 2^-32 (about 2.3e-10) from -2147483648 to just under 2147483648.
//
// # Overflow saturates
//
// No operation wraps and none panics. A result above [Max] is Max, and a result below [Min] is
// Min. Code that needs to know can compare the result with Max and Min.
//
// # Division by zero saturates too
//
// x.Div(0) is Max for positive x, Min for negative x and 0 for 0. There is no NaN to return, and a
// panic inside a system would abort the tick.
//
// # Rounding
//
// [Fixed.Mul], [Fixed.Div], [FromRatio] and [FromFloat64] return the exact result rounded to the
// nearest representable value, and an exact tie rounds away from zero, as [math.Round] does. The
// rule is symmetric: negating an operand negates the result.
//
// # Comparison
//
// Fixed is an integer type, so ==, <, the min and max builtins and [cmp.Compare] all work on it
// directly and order values numerically. There are no comparison methods.
package fixed

import (
	"math"
	"math/bits"
	"strconv"
)

// Fixed is a Q32.32 fixed-point number. The zero value is 0. The underlying integer is the value
// multiplied by 2^32; converting to and from int64 exposes it for encoding.
type Fixed int64

const (
	fracBits = 32
	fracMask = 1<<fracBits - 1
	half     = 1 << (fracBits - 1)
	// minMagnitude is |Min|, which does not fit in an int64.
	minMagnitude = 1 << 63

	// One is the value 1.
	One Fixed = 1 << fracBits
	// Epsilon is the smallest positive value, 2^-32.
	Epsilon Fixed = 1
	// Max is the largest value, 2^31 - 2^-32.
	Max Fixed = math.MaxInt64
	// Min is the smallest value, -2^31.
	Min Fixed = math.MinInt64
)

// FromInt returns n as a Fixed. It saturates when n is outside [-2^31, 2^31-1].
func FromInt(n int64) Fixed {
	switch {
	case n > math.MaxInt32:
		return Max
	case n < math.MinInt32:
		return Min
	default:
		return Fixed(n << fracBits)
	}
}

// FromRatio returns num/den rounded to the nearest Fixed, ties away from zero. It saturates on
// overflow, and a zero den follows the rule of [Fixed.Div].
func FromRatio(num, den int64) Fixed {
	// (num/2^32) / (den/2^32) is num/den, so this is the division of two raw values.
	return Fixed(num).Div(Fixed(den))
}

// FromFloat64 returns x rounded to the nearest Fixed, ties away from zero. It saturates on
// overflow and at the infinities, and returns 0 for NaN.
func FromFloat64(x float64) Fixed {
	// Scaling by a power of two is exact in range. Clamp before converting
	// because the upper endpoint (2^63 raw units) does not fit in an int64.
	raw := math.Round(x * (1 << fracBits))

	switch {
	case math.IsNaN(raw):
		return 0
	case raw >= minMagnitude:
		return Max
	case raw <= -minMagnitude:
		return Min
	default:
		return Fixed(raw)
	}
}

// Add returns f + g, saturating on overflow.
func (f Fixed) Add(g Fixed) Fixed {
	sum := f + g
	// Overflow happened exactly when both operands have one sign and the sum has the other.
	if (f^sum)&(g^sum) < 0 {
		return saturated(f < 0)
	}

	return sum
}

// Sub returns f - g, saturating on overflow.
func (f Fixed) Sub(g Fixed) Fixed {
	diff := f - g
	// Overflow happened exactly when the operands differ in sign and the result's sign is not f's.
	if (f^g)&(f^diff) < 0 {
		return saturated(f < 0)
	}

	return diff
}

// Neg returns -f. Min has no positive counterpart, so Min.Neg() is Max.
func (f Fixed) Neg() Fixed {
	if f == Min {
		return Max
	}

	return -f
}

// Abs returns the magnitude of f. Min.Abs() is Max.
func (f Fixed) Abs() Fixed {
	if f < 0 {
		return f.Neg()
	}

	return f
}

// Mul returns f * g rounded to the nearest Fixed, ties away from zero, saturating on overflow.
func (f Fixed) Mul(g Fixed) Fixed {
	neg := (f < 0) != (g < 0)

	// The exact product of the raw values is a 128-bit number with 64 fraction bits.
	hi, lo := bits.Mul64(magnitude(f), magnitude(g))

	// Round to 32 fraction bits: add half of the last kept unit, then drop the low 32 bits.
	lo, carry := bits.Add64(lo, half, 0)
	hi += carry

	if hi > fracMask {
		return saturated(neg) // the result needs more than 64 bits
	}

	return signed(hi<<fracBits|lo>>fracBits, neg)
}

// Div returns f / g rounded to the nearest Fixed, ties away from zero, saturating on overflow.
// Division by zero saturates by the sign of f; 0 divided by 0 is 0.
func (f Fixed) Div(g Fixed) Fixed {
	if g == 0 {
		if f == 0 {
			return 0
		}

		return saturated(f < 0)
	}

	neg := (f < 0) != (g < 0)
	num, den := magnitude(f), magnitude(g)

	// The quotient of the raw values needs 32 more fraction bits: divide num * 2^32 by den.
	hi, lo := num>>fracBits, num<<fracBits
	if hi >= den {
		return saturated(neg) // the quotient needs more than 64 bits
	}

	quo, rem := bits.Div64(hi, lo, den)

	// Round up when the remainder is at least half the divisor. rem < den, so den-rem cannot
	// underflow, and the comparison cannot overflow the way 2*rem could.
	if rem >= den-rem {
		quo++
		if quo == 0 {
			return saturated(neg)
		}
	}

	return signed(quo, neg)
}

// Floor returns the greatest integer less than or equal to f.
func (f Fixed) Floor() int64 {
	return int64(f >> fracBits) // an arithmetic shift rounds toward negative infinity
}

// Ceil returns the least integer greater than or equal to f.
func (f Fixed) Ceil() int64 {
	n := f.Floor()
	if f&fracMask != 0 {
		n++
	}

	return n
}

// Round returns the integer nearest to f, with ties away from zero.
func (f Fixed) Round() int64 {
	n := f.Floor()

	// frac is the distance above the floor, in units of 2^-32. Exactly half is a tie: away from
	// zero is up for a positive value and down, to the floor, for a negative one.
	frac := f & fracMask
	if frac > half || (frac == half && f > 0) {
		n++
	}

	return n
}

// Float64 returns the float64 nearest to f, ties to even.
func (f Fixed) Float64() float64 {
	const scale = 1.0 / (1 << fracBits)

	// The integer-to-float conversion rounds once, correctly, and scaling by a power of two is
	// exact, so the product is the correctly rounded value.
	return float64(f) * scale
}

// String formats f as a decimal with the fewest fraction digits that still identify it: parsing
// the text and rounding to the nearest Fixed gives f back. Integers print without a point. At
// most ten fraction digits are ever needed.
func (f Fixed) String() string {
	mag := magnitude(f)

	var (
		raw [24]byte
		buf = raw[:0]
	)

	if f < 0 {
		buf = append(buf, '-')
	}

	buf = strconv.AppendUint(buf, mag>>fracBits, 10)

	frac := mag & fracMask
	if frac == 0 {
		return string(buf)
	}

	const maxDigits = 10

	pow := uint64(1)

	for digits := 1; digits <= maxDigits; digits++ {
		pow *= 10

		// scaled is frac/2^32 as a whole number of 10^-digits units, rounded half up.
		hi, lo := bits.Mul64(frac, pow)
		lo, carry := bits.Add64(lo, half, 0)
		scaled := (hi+carry)<<fracBits | lo>>fracBits

		// Parse it back: scaled/pow as a whole number of 2^-32 units, rounded half up.
		lo, carry = bits.Add64(scaled<<fracBits, pow/2, 0)
		back, _ := bits.Div64(scaled>>fracBits+carry, lo, pow)

		// Ten digits resolve 10^-10, finer than half of 2^-32, so the last round always matches.
		if back != frac && digits < maxDigits {
			continue
		}

		var scratch [16]byte

		text := strconv.AppendUint(scratch[:0], scaled, 10)

		buf = append(buf, '.')
		for range digits - len(text) {
			buf = append(buf, '0')
		}

		return string(append(buf, text...))
	}

	return string(buf) // not reached: the loop returns on its last round
}

// magnitude returns |f| as an unsigned integer; |Min| is 2^63, which fits.
func magnitude(f Fixed) uint64 {
	if f < 0 {
		return -uint64(f) //nolint:gosec // G115: two's-complement negation is the magnitude, 2^63 included
	}

	return uint64(f)
}

// signed returns the Fixed with magnitude mag and the given sign, saturating when it is out of
// range.
func signed(mag uint64, neg bool) Fixed {
	if neg {
		if mag >= minMagnitude {
			return Min
		}

		return -Fixed(mag) //nolint:gosec // G115: mag < 2^63 was checked just above
	}

	if mag > math.MaxInt64 {
		return Max
	}

	return Fixed(mag)
}

func saturated(neg bool) Fixed {
	if neg {
		return Min
	}

	return Max
}
