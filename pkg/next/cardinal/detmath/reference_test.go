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

// trigReference computes sines, cosines and arctangents with math/big. It holds pi to enough bits
// to reduce the largest float64 to the last quarter turn and keep refPrec bits of what is left.
type trigReference struct {
	pi *big.Float
}

// piPrec covers a 1024-bit quotient, refPrec bits of remainder and guard bits.
const piPrec = 1024 + refPrec + 128

func newTrigReference() *trigReference {
	// Machin's formula: pi = 16 atan(1/5) - 4 atan(1/239).
	pi := new(big.Float).SetPrec(piPrec).Mul(big.NewFloat(16), bigArcCot(5, piPrec))
	pi.Sub(pi, new(big.Float).SetPrec(piPrec).Mul(big.NewFloat(4), bigArcCot(239, piPrec)))

	return &trigReference{pi: pi}
}

// bigArcCot returns atan(1/n) to prec bits, by its Taylor series in 1/n.
func bigArcCot(n int64, prec uint) *big.Float {
	work := prec + 64
	power := new(big.Float).SetPrec(work).Quo(big.NewFloat(1), new(big.Float).SetInt64(n))
	square := new(big.Float).SetInt64(n * n)
	smallest := new(big.Float).SetMantExp(big.NewFloat(1), -int(work))
	sum := new(big.Float).SetPrec(work)

	for k := int64(0); power.Cmp(smallest) > 0; k++ {
		part := new(big.Float).SetPrec(work).Quo(power, new(big.Float).SetInt64(2*k+1))
		if k%2 == 0 {
			sum.Add(sum, part)
		} else {
			sum.Sub(sum, part)
		}

		power.Quo(power, square)
	}

	return sum
}

// sinCos returns the sine and the cosine of a finite x to about refPrec bits, however large x is
// and however close it lies to a multiple of pi/2.
func (r *trigReference) sinCos(x float64) (*big.Float, *big.Float) {
	// Work with enough bits to hold x to the last quarter turn plus refPrec bits of remainder.
	_, exp := math.Frexp(x)
	prec := uint(refPrec + 64 + max(exp, 0))

	xf := new(big.Float).SetPrec(prec).SetFloat64(x)
	halfPi := new(big.Float).SetPrec(prec).Quo(r.pi, big.NewFloat(2))

	// k is the nearest whole number of quarter turns, and rem what is left: |rem| <= pi/4.
	turns := new(big.Float).SetPrec(prec).Quo(xf, halfPi)
	if turns.Sign() < 0 {
		turns.Sub(turns, big.NewFloat(0.5))
	} else {
		turns.Add(turns, big.NewFloat(0.5))
	}

	k, _ := turns.Int(nil)
	rem := new(big.Float).SetPrec(prec).SetInt(k)
	rem.Mul(rem, halfPi)
	rem.Sub(xf, rem)

	sin, cos := taylorSinCos(rem)

	// Rotate by k quarter turns. And on a negative big.Int is two's complement, so this is k mod 4.
	switch new(big.Int).And(k, big.NewInt(3)).Int64() {
	case 1:
		sin, cos = cos, sin.Neg(sin)
	case 2:
		sin, cos = sin.Neg(sin), cos.Neg(cos)
	case 3:
		sin, cos = cos.Neg(cos), sin
	}

	return sin, cos
}

// taylorSinCos returns the sine and cosine of r, for |r| below 1, by their Taylor series.
func taylorSinCos(r *big.Float) (*big.Float, *big.Float) {
	const terms = 80 // 1/80! is below 2**-390

	sin := new(big.Float).SetPrec(refPrec).Set(r)
	cos := big.NewFloat(1).SetPrec(refPrec)
	term := new(big.Float).SetPrec(refPrec).Set(r) // r**n / n!

	for n := 2; n <= terms; n++ {
		term.Mul(term, r)
		term.Quo(term, new(big.Float).SetInt64(int64(n)))

		switch n % 4 {
		case 0:
			cos.Add(cos, term)
		case 1:
			sin.Add(sin, term)
		case 2:
			cos.Sub(cos, term)
		case 3:
			sin.Sub(sin, term)
		}
	}

	return sin, cos
}

// tan returns the tangent of a finite x.
func (r *trigReference) tan(x float64) *big.Float {
	sin, cos := r.sinCos(x)

	return sin.Quo(sin, cos)
}

// atan returns the arctangent of a finite t to about refPrec bits.
func (r *trigReference) atan(t *big.Float) *big.Float {
	const (
		work     = refPrec + 64
		halvings = 8  // leaves an argument below 2**-8
		terms    = 40 // and 2**(-8*81) is far below 2**-work
	)

	one := big.NewFloat(1)
	a := new(big.Float).SetPrec(work).Abs(t)

	// Above 1, atan(a) = pi/2 - atan(1/a).
	inverted := a.Cmp(one) > 0
	if inverted {
		a.Quo(one, a)
	}

	// atan(a) = 2 atan(a / (1 + sqrt(1 + a*a))), eight times over.
	for range halvings {
		root := new(big.Float).SetPrec(work).Mul(a, a)
		root.Add(root, one)
		root.Sqrt(root)
		root.Add(root, one)
		a.Quo(a, root)
	}

	// atan(a) = a - a**3/3 + a**5/5 - ...
	square := new(big.Float).SetPrec(work).Mul(a, a)
	power := new(big.Float).SetPrec(work).Set(a)
	sum := new(big.Float).SetPrec(work).Set(a)

	for n := int64(1); n <= terms; n++ {
		power.Mul(power, square)

		part := new(big.Float).SetPrec(work).Quo(power, new(big.Float).SetInt64(2*n+1))
		if n%2 == 1 {
			sum.Sub(sum, part)
		} else {
			sum.Add(sum, part)
		}
	}

	sum.SetMantExp(sum, halvings)

	if inverted {
		halfPi := new(big.Float).SetPrec(work).Quo(r.pi, big.NewFloat(2))
		sum.Sub(halfPi, sum)
	}

	if t.Sign() < 0 {
		sum.Neg(sum)
	}

	return sum
}

// atan2 returns the angle of the point (x, y) for finite, non-zero x and y.
func (r *trigReference) atan2(y, x float64) *big.Float {
	slope := new(big.Float).SetPrec(refPrec+64).Quo(bigFloat(y), bigFloat(x))
	angle := r.atan(slope)

	switch {
	case x > 0:
	case y > 0:
		angle.Add(angle, r.pi)
	default:
		angle.Sub(angle, r.pi)
	}

	return angle
}

// nearest returns the float64 nearest to x, with overflow to an infinity and underflow through
// the subnormals to zero.
func nearest(x *big.Float) float64 {
	f, _ := x.Float64()

	return f
}
