// The algorithm and the table in this file are from the Go standard library (math/trig_reduce.go),
// Copyright 2018 The Go Authors, BSD-style license; see LICENSE in this directory.
//
// Changes from the standard library: the product that is returned is explicitly rounded, and the
// table is a function instead of a package variable so that nothing can write to it.

package detmath

import (
	"math"
	"math/bits"
)

// reduceHuge is [reduce] for x at or above reduceThreshold: the Payne-Hanek range reduction by
// pi/4. It returns the octant number modulo 8, made even, and the remainder in radians.
//
// The implementation is based on "Argument Reduction for Huge Arguments: Good to the Last Bit",
// K. C. Ng et al, March 24, 1992. It multiplies the mantissa of x by the 192 bits of 4/pi that
// decide the answer, in 64-bit integer arithmetic, which is exact. The fraction of an octant
// that comes out is then cut to the 53 bits of a float64, and its product with pi/4 is rounded:
// those two steps are the whole error of the reduction, up to 3e-16 radians.
func reduceHuge(x float64) (uint64, float64) {
	const pi4 = math.Pi / 4

	// Split x into an integer mantissa and an exponent: x = ix × 2**exp.
	ix := math.Float64bits(x)
	exp := int(ix>>mantissaBits&exponentMask) - exponentBias - mantissaBits
	ix &^= exponentMask << mantissaBits
	ix |= 1 << mantissaBits

	// Pick the three digits of 4/pi, (z0, z1, z2), whose product with ix has its leading digit
	// at exponent -61.
	at := uint(exp + 61) // exp >= -23 because x >= 2^29, so the sum is positive
	digit, bitshift := at/64, at%64
	z0 := (fourOverPiDigit(digit) << bitshift) | (fourOverPiDigit(digit+1) >> (64 - bitshift))
	z1 := (fourOverPiDigit(digit+1) << bitshift) | (fourOverPiDigit(digit+2) >> (64 - bitshift))
	z2 := (fourOverPiDigit(digit+2) << bitshift) | (fourOverPiDigit(digit+3) >> (64 - bitshift))

	// Multiply the mantissa by the digits and keep the upper two digits of the product.
	z2hi, _ := bits.Mul64(z2, ix)
	z1hi, z1lo := bits.Mul64(z1, ix)
	z0lo := z0 * ix
	lo, carry := bits.Add64(z1lo, z2hi, 0)
	hi, _ := bits.Add64(z0lo, z1hi, carry)

	// The top three bits are the octant.
	j := hi >> 61

	// The rest is the fraction of an octant. Find its magnitude, clear the implicit mantissa bit
	// and shift the mantissa into place, then add the exponent.
	hi = hi<<3 | lo>>61
	lz := uint(bits.LeadingZeros64(hi))
	e := uint64(exponentBias - (lz + 1))
	hi = (hi << (lz + 1)) | (lo >> (64 - (lz + 1)))
	hi >>= 64 - mantissaBits
	hi |= e << mantissaBits
	z := math.Float64frombits(hi)

	// Map zeros to the origin.
	if j&1 == 1 {
		j++
		j &= 7
		z--
	}

	// The fraction of an octant, in radians.
	return j, float64(z * pi4)
}

// fourOverPiDigit returns digit i of the binary expansion of 4/pi in base 2^64:
// 4/pi is the sum of digit i × 2**(-64 i). The leading one bit and 19 more digits are 1217 bits,
// enough for the largest float64 exponent.
func fourOverPiDigit(i uint) uint64 {
	return [...]uint64{
		0x0000000000000001,
		0x45f306dc9c882a53,
		0xf84eafa3ea69bb81,
		0xb6c52b3278872083,
		0xfca2c757bd778ac3,
		0x6e48dc74849ba5c0,
		0x0c925dd413a32439,
		0xfc3bd63962534e7d,
		0xd1046bea5d768909,
		0xd338e04d68befc82,
		0x7323ac7306a673e9,
		0x3908bf177bf25076,
		0x3ff12fffbc0b301f,
		0xde5e2316b414da3e,
		0xda6cfd9e4f96136e,
		0x9e8c7ecd3cbfd45a,
		0xea4f758fd7cbe2f6,
		0x7a0e73ef14a525d4,
		0xd7f6bf623f1aba10,
		0xac06608df8f6d757,
	}[i]
}
