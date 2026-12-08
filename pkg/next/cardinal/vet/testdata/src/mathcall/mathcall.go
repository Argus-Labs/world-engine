// Package mathcall is the fixture of the mathcall analyzer.
package mathcall

import (
	"math"
	"math/cmplx"
)

// Everything here is in the exact set, or is not a function at all: no diagnostics.
func exact(x, y float64) float64 {
	a := math.Sqrt(x) + math.Abs(y) + math.Floor(x) + math.Ceil(y) + math.Trunc(x)
	b := math.Round(x) + math.RoundToEven(y) + math.Mod(x, y) + math.Remainder(x, y)
	c := math.Min(x, y) + math.Max(x, y) + math.Copysign(x, y)

	if math.Signbit(x) || math.IsNaN(y) || math.IsInf(x, 0) {
		return math.Inf(1) + math.NaN()
	}

	bits := math.Float64bits(x) + uint64(math.Float32bits(float32(y)))
	d := math.Float64frombits(bits) + float64(math.Float32frombits(uint32(bits)))

	// Constants are not functions.
	e := math.Pi + math.MaxFloat64 + math.SmallestNonzeroFloat64 + float64(math.MaxInt32)

	return a + b + c + d + e
}

func transcendental(x, y float64) float64 {
	a := math.Sin(x)                 // want `math\.Sin is not bit-identical across architectures`
	a += math.Cos(x)                 // want `math\.Cos is not bit-identical across architectures`
	a += math.Tan(x)                 // want `math\.Tan is not bit-identical across architectures`
	a += math.Atan2(y, x)            // want `math\.Atan2 is not bit-identical across architectures`
	a += math.Hypot(x, y)            // want `math\.Hypot is not bit-identical across architectures`
	a += math.Exp(x) + math.Log(y)   // want `math\.Exp is not bit-identical` `math\.Log is not bit-identical`
	a += math.Pow(x, y)              // want `math\.Pow is not bit-identical across architectures`
	a += math.Cbrt(x)                // want `math\.Cbrt is not bit-identical across architectures`
	a += math.Log2(x) + math.Exp2(y) // want `math\.Log2 is not` `math\.Exp2 is not`
	a += math.FMA(x, y, a)           // want `math\.FMA is not bit-identical across architectures`

	return a
}

// A function value is reported where it is taken: the call happens out of sight.
func functionValues(xs []float64) float64 {
	apply := func(f func(float64) float64) float64 { return f(xs[0]) }

	return apply(math.Sqrt) + apply(math.Sinh) // want `math\.Sinh is not bit-identical across architectures`
}

var table = map[string]func(float64) float64{
	"floor": math.Floor,
	"asin":  math.Asin, // want `math\.Asin is not bit-identical across architectures`
}

func complexNumbers(z complex128) float64 {
	if cmplx.IsNaN(z) || cmplx.IsInf(cmplx.Conj(z)) {
		return 0
	}

	return cmplx.Abs(z) + // want `cmplx\.Abs is not bit-identical across architectures`
		real(cmplx.Exp(z)) // want `cmplx\.Exp is not bit-identical across architectures`
}

// The escape hatch, with its reason, in each place it may go.
func allowed(x float64) float64 {
	a := math.Sin(x) //cardinal:allow mathcall display only, never stored in state

	//cardinal:allow mathcall display only, never stored in state
	b := math.Cos(x)

	// A comment for another rule does not cover this one.
	c := math.Tan(x) //cardinal:allow nondet wrong rule // want `math\.Tan is not bit-identical across architectures`

	return a + b + c
}

//cardinal:allow mathcall this whole function builds a debug overlay
func allowedFunction(x float64) float64 {
	return math.Sin(x) + math.Cos(x)
}

// A method named like a math function is not a math function.
type angle float64

func (a angle) Sin() float64 { return float64(a) }

func methods(a angle) float64 { return a.Sin() }
