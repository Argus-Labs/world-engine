package detmath

import "math"

// Hypot returns sqrt(p*p + q*q), without the overflow or underflow the direct formula would
// have: it overflows only when the result does.
//
// It is at most 2 ulp from the correctly rounded value and at most 2 ulp from [math.Hypot]. It
// scales by the larger operand, max × sqrt(1 + (min/max)²), which is the formula of the standard
// library's amd64 assembly, so on amd64 the two are equal bit for bit. On arm64 [math.Hypot] is the
// same formula with a fused multiply-add in it, which is where the 2 ulp come from.
//
// Special cases: Hypot is +Inf when either argument is infinite, even if the other is NaN, and
// [NaN] when either is NaN otherwise.
func Hypot(p, q float64) float64 {
	p, q = math.Abs(float64(p)), math.Abs(float64(q))

	switch {
	case math.IsInf(p, 1) || math.IsInf(q, 1):
		return math.Inf(1)
	case math.IsNaN(p) || math.IsNaN(q):
		return NaN()
	}

	if p < q {
		p, q = q, p
	}

	if p == 0 {
		return 0
	}

	q /= p

	return float64(p * math.Sqrt(1+float64(q*q)))
}
