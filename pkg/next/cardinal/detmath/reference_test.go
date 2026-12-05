package detmath_test

import (
	"math"
	"math/big"
)

// High-precision references computed with math/big. Package math cannot referee the accuracy
// tests on its own: its results differ between targets, and on amd64 its assembly is wrong at
// the edges ([math.Exp] overflows 0.35 early and [math.Log] mishandles subnormal arguments).

// refPrec is the working precision in bits. It leaves more than 200 guard bits over a float64
// after the squarings in bigExp.
const refPrec = 320

func bigFloat(x float64) *big.Float { return new(big.Float).SetPrec(refPrec).SetFloat64(x) }

// bigExp returns e**x to refPrec bits. It halves the argument until the Taylor series converges
// in a few dozen terms, then squares the result back up.
func bigExp(x *big.Float) *big.Float {
	const halvings = 24

	r := new(big.Float).SetPrec(refPrec).SetMantExp(x, -halvings)

	sum := big.NewFloat(1).SetPrec(refPrec)
	term := big.NewFloat(1).SetPrec(refPrec)

	for n := 1; n < 40; n++ {
		term.Mul(term, r)
		term.Quo(term, big.NewFloat(float64(n)).SetPrec(refPrec))
		sum.Add(sum, term)
	}

	for range halvings {
		sum.Mul(sum, sum)
	}

	return sum
}

// bigLog returns the natural logarithm of a finite positive x to well beyond float64 precision,
// by Halley's iteration on bigExp from a float64 starting point.
func bigLog(x float64) *big.Float {
	// Start from the logarithm of the fraction plus the exponent's share. Splitting first keeps
	// the starting point right for subnormal x whatever math.Log does with them.
	frac, exp := math.Frexp(x)
	y := bigFloat(math.Log(frac) + float64(exp)*math.Ln2)
	target := bigFloat(x)

	// y += 2 * (x - e**y) / (x + e**y) triples the number of correct digits each round.
	for range 3 {
		ey := bigExp(y)
		num := new(big.Float).SetPrec(refPrec).Sub(target, ey)
		den := new(big.Float).SetPrec(refPrec).Add(target, ey)
		step := num.Quo(num, den)
		y.Add(y, step.Mul(step, big.NewFloat(2)))
	}

	return y
}

// bigHypot returns sqrt(p*p + q*q) for finite p and q. The precision covers the exact sum of two
// squares anywhere in the float64 range.
func bigHypot(p, q float64) *big.Float {
	const prec = 4400

	p2 := new(big.Float).SetPrec(prec).SetFloat64(p)
	q2 := new(big.Float).SetPrec(prec).SetFloat64(q)
	sum := p2.Mul(p2, p2).Add(p2, q2.Mul(q2, q2))

	return sum.Sqrt(sum)
}

// bigPowInt returns x**n for a finite, non-zero x and a small n, exactly for n >= 0 and to more
// than 4000 bits for n < 0.
func bigPowInt(x float64, n int) *big.Float {
	const prec = 53*80 + 64

	result := big.NewFloat(1).SetPrec(prec)
	base := new(big.Float).SetPrec(prec).SetFloat64(x)

	count := n
	if count < 0 {
		count = -count
	}

	for range count {
		result.Mul(result, base)
	}

	if n < 0 {
		result.Quo(big.NewFloat(1).SetPrec(prec), result)
	}

	return result
}

// nearest returns the float64 nearest to x, with overflow to an infinity and underflow through
// the subnormals to zero.
func nearest(x *big.Float) float64 {
	f, _ := x.Float64()

	return f
}
