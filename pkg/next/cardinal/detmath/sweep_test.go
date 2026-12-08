package detmath_test

import (
	"math"
	"slices"
)

// The input sweeps. Every input is built from integer arithmetic on bit patterns, or from a single
// multiply of an integer by a constant, so the same inputs come out on every target: nothing here
// can be fused, and nothing here calls a function under test.

// splitMix is an integer-only generator.
type splitMix struct{ state uint64 }

func (r *splitMix) next() uint64 {
	r.state += 0x9E3779B97F4A7C15
	z := r.state
	z = (z ^ (z >> 30)) * 0xBF58476D1CE4E5B9
	z = (z ^ (z >> 27)) * 0x94D049BB133111EB

	return z ^ (z >> 31)
}

// between returns an integer in [lo, hi].
func (r *splitMix) between(lo, hi int) int {
	return lo + int(r.next()%uint64(hi-lo+1))
}

// float returns a float64 with a random sign and mantissa and an unbiased binary exponent in
// [loExp, hiExp].
func (r *splitMix) float(loExp, hiExp int) float64 {
	bits := r.next()&(1<<63|(1<<52-1)) | uint64(r.between(loExp, hiExp)+1023)<<52

	return math.Float64frombits(bits)
}

// anyBits returns a float64 from 64 random bits: every exponent, subnormals, infinities and NaNs
// with arbitrary payloads included.
func (r *splitMix) anyBits() float64 { return math.Float64frombits(r.next()) }

const (
	canonicalNaN = 0x7FF8000000000000
	negativeNaN  = 0xFFF8000000000000 // what amd64 generates
	goNaN        = 0x7FF8000000000001 // what math.NaN returns
	signalingNaN = 0x7FF0000000000001
	payloadNaN   = 0xFFF123456789ABCD
)

// nanInputs are NaNs with different signs, quiet bits and payloads.
func nanInputs() []float64 {
	return []float64{
		math.Float64frombits(canonicalNaN), math.Float64frombits(negativeNaN), math.Float64frombits(goNaN),
		math.Float64frombits(signalingNaN), math.Float64frombits(payloadNaN),
	}
}

// edgeInputs are the values every function sees: zeros, subnormals, the ends of the normal range,
// infinities, NaNs and huge arguments.
func edgeInputs() []float64 {
	const (
		largestSubnormal = 0x000FFFFFFFFFFFFF
		smallestNormal   = 0x0010000000000000
	)

	positive := []float64{
		0, math.SmallestNonzeroFloat64, 2 * math.SmallestNonzeroFloat64, math.Float64frombits(largestSubnormal),
		math.Float64frombits(smallestNormal), 1e-300, 1e-100, 1e-20, 1e-10, 1e-5, 0.001, 0.1, 0.25, 0.5,
		math.Nextafter(1, 0), 1, math.Nextafter(1, 2), 1.5, 2, math.E, 3, math.Pi, 4, 10, 100, 1000,
		1 << 20, 1 << 31, 1 << 32, 1 << 52, 1 << 53, 1 << 62, 1 << 63, 1 << 64, 1e10, 1e15, 1e22, 1e100,
		1e300, math.MaxFloat64 / 2, math.MaxFloat64, math.Inf(1),
	}

	edges := nanInputs()
	for _, v := range positive {
		edges = append(edges, v, -v)
	}

	return edges
}

// withNeighbours returns x and the float64 on either side of it.
func withNeighbours(x float64) []float64 {
	return []float64{x, math.Nextafter(x, math.Inf(1)), math.Nextafter(x, math.Inf(-1))}
}

// angleInputs is the sweep for Sin, Cos, Sincos and Tan: a grid over [-4pi, 4pi], the multiples
// of pi/4 with their float64 neighbours (where the octant changes, and where a function crosses
// zero or has a pole), the same for multiples large enough to strain the argument reduction, both
// sides of the switch between the two reductions, and random arguments of every size.
func angleInputs(random int) []float64 {
	inputs := edgeInputs()

	const (
		gridSteps = 384
		gridStep  = math.Pi / 96
		// reduceThreshold in detmath: from here on the reduction is Payne-Hanek.
		threshold = 1 << 29
	)

	for k := -gridSteps; k <= gridSteps; k++ {
		inputs = append(inputs, float64(k)*gridStep)
	}

	for k := -16; k <= 16; k++ {
		inputs = append(inputs, withNeighbours(float64(k)*(math.Pi/4))...)
	}

	// 2^e - 1, 2^e and 2^e + 1 quarter turns, on both sides of zero. Past 2^52 the three are one
	// float64, which is fine: the point is an argument of that size next to a zero.
	for e := 4; e <= 60; e += 4 {
		for _, k := range []int64{1<<e - 1, 1 << e, 1<<e + 1} {
			at := float64(k) * (math.Pi / 2)
			inputs = append(inputs, withNeighbours(at)...)
			inputs = append(inputs, -at)
		}
	}

	for _, at := range []float64{threshold, threshold - 0.5, threshold + 1, 2 * threshold} {
		inputs = append(inputs, withNeighbours(at)...)
		inputs = append(inputs, -at)
	}

	rng := &splitMix{state: 0xA9612E}

	for i := range random {
		switch i % 4 {
		case 0:
			inputs = append(inputs, rng.float(-1022, 1023)) // the whole normal range
		case 1:
			inputs = append(inputs, rng.anyBits())
		case 2:
			inputs = append(inputs, rng.float(18, 40)) // large angles, on both sides of the switch
		default:
			inputs = append(inputs, rng.float(-12, 8)) // ordinary angles
		}
	}

	return inputs
}

// atanInputs is the sweep for Atan: a grid over [-8, 8], the two arguments where the range
// reduction changes with their float64 neighbours, and random arguments of every size.
func atanInputs(random int) []float64 {
	inputs := edgeInputs()

	const (
		gridSteps = 512
		gridStep  = 1.0 / 64
		direct    = 0.66                   // up to here the series is used as it is
		tan3Pi8   = 2.41421356237309504880 // past here the argument is inverted
	)

	for k := -gridSteps; k <= gridSteps; k++ {
		inputs = append(inputs, float64(k)*gridStep)
	}

	for _, at := range []float64{direct, tan3Pi8} {
		for _, v := range withNeighbours(at) {
			inputs = append(inputs, v, -v)
		}
	}

	rng := &splitMix{state: 0xA7A9}

	for i := range random {
		switch i % 4 {
		case 0:
			inputs = append(inputs, rng.float(-1022, 1023)) // the whole normal range
		case 1:
			inputs = append(inputs, rng.anyBits())
		default:
			inputs = append(inputs, rng.float(-10, 6)) // ordinary slopes
		}
	}

	return inputs
}

// pairInputs is the sweep for the two-argument functions, Atan2 and Hypot: every pair of a short
// edge list, an integer lattice (every direction a tile grid can produce), and random pairs with
// similar and with wildly different magnitudes.
func pairInputs(random int) [][2]float64 {
	edges := slices.Concat(nanInputs()[:2], []float64{
		0, math.Copysign(0, -1), math.SmallestNonzeroFloat64, -math.SmallestNonzeroFloat64, 1e-300, -1e-300,
		0.5, -0.5, 1, -1, 3, -3, 1e10, -1e10, 1e300, -1e300, math.MaxFloat64, -math.MaxFloat64,
		math.Inf(1), math.Inf(-1),
	})

	var pairs [][2]float64

	for _, a := range edges {
		for _, b := range edges {
			pairs = append(pairs, [2]float64{a, b})
		}
	}

	const lattice = 9
	for i := -lattice; i <= lattice; i++ {
		for j := -lattice; j <= lattice; j++ {
			pairs = append(pairs, [2]float64{float64(i), float64(j)})
		}
	}

	rng := &splitMix{state: 0xD157A9CE}

	for i := range random {
		switch i % 4 {
		case 0:
			pairs = append(pairs, [2]float64{rng.float(-1022, 1023), rng.float(-1022, 1023)})
		case 1:
			pairs = append(pairs, [2]float64{rng.anyBits(), rng.anyBits()})
		default:
			pairs = append(pairs, [2]float64{rng.float(-10, 12), rng.float(-10, 12)})
		}
	}

	return pairs
}

// expInputs is the sweep for Exp: a grid over the whole range that gives a finite result, the
// overflow and underflow thresholds with their neighbours, and tiny arguments.
func expInputs(random int) []float64 {
	inputs := edgeInputs()

	const (
		gridSteps = 600
		gridStep  = 1.25
		overflow  = 7.09782712893383973096e+02
		underflow = -7.45133219101941108420e+02
		subnormal = -708.3964185322641 // exp of this is the smallest normal float64
	)

	for k := -gridSteps; k <= gridSteps; k++ {
		inputs = append(inputs, float64(k)*gridStep)
	}

	for _, at := range []float64{overflow, underflow, subnormal, 1.0 / (1 << 28), -1.0 / (1 << 28), math.Ln2 / 2} {
		inputs = append(inputs, at, math.Nextafter(at, math.Inf(1)), math.Nextafter(at, math.Inf(-1)))
	}

	rng := &splitMix{state: 0xE4B0}

	for i := range random {
		switch i % 4 {
		case 0:
			inputs = append(inputs, rng.anyBits())
		case 1:
			inputs = append(inputs, rng.float(-60, -1))
		default:
			inputs = append(inputs, rng.float(-1, 9)) // magnitudes from 0.5 to 1024
		}
	}

	return inputs
}

// logInputs is the sweep for Log: powers of two across the whole range, values around 1 where the
// result changes sign, and random values of every magnitude.
func logInputs(random int) []float64 {
	inputs := edgeInputs()

	for exp := -1074; exp <= 1023; exp += 7 {
		inputs = append(inputs, math.Ldexp(1, exp))
	}

	// Step through the floats next to 1 by adding to the bit pattern, not to the value.
	const nearOne = 200

	one := math.Float64bits(1)

	for k := range nearOne {
		step := uint64(k) << 38
		inputs = append(inputs, math.Float64frombits(one+step), math.Float64frombits(one-step))
	}

	rng := &splitMix{state: 0x106}

	for i := range random {
		switch i % 4 {
		case 0:
			inputs = append(inputs, rng.anyBits())
		case 1:
			inputs = append(inputs, math.Abs(rng.float(-1022, 1023)))
		default:
			inputs = append(inputs, math.Abs(rng.float(-20, 20)))
		}
	}

	return inputs
}

type powInput struct {
	x float64
	n int
}

// powInputs is the sweep for PowInt: every special base against every special exponent, and
// random ordinary bases with small exponents.
func powInputs(random int) []powInput {
	bases := slices.Concat(nanInputs()[:2], []float64{
		0, math.Copysign(0, -1), math.Inf(1), math.Inf(-1), 1, -1, math.Nextafter(1, 0), math.Nextafter(1, 2),
		0.5, -0.5, 0.9, 1.0000001, 1.1, 1.5, -1.5, 2, -2, 3, 10, -10, 0.1, math.SmallestNonzeroFloat64,
		1e-300, 1e-5, 1e5, 1e150, -1e150, math.MaxFloat64, -math.MaxFloat64, math.Sqrt2, math.Pi,
	})
	exponents := []int{
		0, 1, 2, 3, 4, 5, 7, 8, 10, 16, 17, 31, 32, 63, 64, 100, 1000, 1023, 1074, 1075, 4096, 65536,
		1 << 31, 1 << 53, math.MaxInt64,
	}

	var inputs []powInput

	for _, x := range bases {
		for _, n := range exponents {
			inputs = append(inputs, powInput{x, n}, powInput{x, -n})
		}

		inputs = append(inputs, powInput{x, math.MinInt64})
	}

	rng := &splitMix{state: 0x90E}

	for i := range random {
		x := rng.float(-3, 3)
		if i%5 == 0 {
			x = rng.float(-200, 200)
		}

		inputs = append(inputs, powInput{x, rng.between(-70, 70)})
	}

	return inputs
}

// conversionInputs is the sweep for the float-to-integer conversions: every range boundary with
// its float64 neighbours, fractions that must truncate, and random values that are mostly in
// range for one width and out of range for another.
func conversionInputs(random int) []float64 {
	inputs := edgeInputs()

	bounds := []float64{0.5, 1, 255, 256, 32767, 32768, 65535, 65536, 1 << 31, 1<<31 + 1, 1 << 32, 1 << 63, 1 << 64}
	for _, at := range bounds {
		for _, v := range []float64{at, math.Nextafter(at, 0), math.Nextafter(at, math.Inf(1)), at - 0.5, at + 0.5} {
			inputs = append(inputs, v, -v)
		}
	}

	rng := &splitMix{state: 0xC0117E47}

	for i := range random {
		switch i % 4 {
		case 0:
			inputs = append(inputs, rng.anyBits())
		case 1:
			inputs = append(inputs, rng.float(-3, 70))
		default:
			inputs = append(inputs, rng.float(-3, 33))
		}
	}

	return inputs
}

// nanSweep is the sweep for Canonical: NaNs of every shape between ordinary values.
func nanSweep(random int) []float64 {
	inputs := edgeInputs()

	rng := &splitMix{state: 0x7A7}

	for i := range random {
		bits := rng.next()
		if i%2 == 0 {
			bits |= 0x7FF << 52 // force the exponent of an infinity or NaN
		}

		inputs = append(inputs, math.Float64frombits(bits))
	}

	return inputs
}
