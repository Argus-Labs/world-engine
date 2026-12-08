// Package probe is a consumer of the framework's float API, written the way careless game code
// would be: every exported float function of fixed and detmath is handed unrounded products as
// arguments, and its result goes straight into an add and a subtract.
//
// A function can pass its own assembly scan and still fuse here. Once it is inlined, a product it
// returns unrounded meets this package's add, and a product it receives meets its own add. The
// gate scans this package and requires that the compiler emitted no fused multiply-add: that
// holds only if the framework rounds what it returns and what it receives.
//
// It lives under testdata so no normal build compiles it.
package probe

import (
	"github.com/argus-labs/world-engine/pkg/next/cardinal/detmath"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/fixed"
)

// Results keeps every value alive so nothing is optimised away.
type Results struct {
	Sums  [30]float64
	Ints  [4]int64
	Fixed [2]fixed.Fixed
}

// Run exercises the API. a, b, c and d arrive at run time, so nothing is folded.
//
//go:noinline
func Run(a, b, c, d float64, n int, f fixed.Fixed) Results {
	var r Results

	// Results into an add and into a subtract.
	r.Sums[0] = c + detmath.Hypot(a, b)
	r.Sums[1] = c - detmath.Hypot(a, b)
	r.Sums[2] = c + detmath.Sin(a)
	r.Sums[3] = c - detmath.Cos(a)
	r.Sums[4] = c + detmath.Atan2(a, b)
	r.Sums[5] = c - detmath.Atan2(a, b)
	r.Sums[6] = c + detmath.PowInt(a, n)
	r.Sums[7] = c - detmath.PowInt(a, n)
	r.Sums[8] = c + detmath.Exp(a)
	r.Sums[9] = c - detmath.Exp(a)
	r.Sums[10] = c + detmath.Log(a)
	r.Sums[11] = c - detmath.Log(a)
	r.Sums[12] = c + detmath.Canonical(a)
	r.Sums[13] = c - float64(detmath.Canonical32(float32(a)))
	r.Sums[14] = c + f.Float64()
	r.Sums[15] = c - f.Float64()

	sin, cos := detmath.Sincos(a)
	r.Sums[16] = c + sin
	r.Sums[17] = c - cos
	r.Sums[24] = c + detmath.Tan(a)
	r.Sums[25] = c - detmath.Tan(a)
	r.Sums[26] = c + detmath.Atan(a)
	r.Sums[27] = c - detmath.Atan(a)

	// Unrounded products as arguments, with the results into an add again.
	r.Sums[18] = d + detmath.Hypot(a*b, c*d)
	r.Sums[19] = d - detmath.Atan2(a*b, c*d)
	r.Sums[20] = d + detmath.Sin(a*b) - detmath.Cos(c*d)
	r.Sums[21] = d + detmath.PowInt(a*b, n) - detmath.Exp(c*d)
	r.Sums[22] = d - detmath.Log(a*b)
	r.Sums[23] = d + detmath.Canonical(a*b)
	r.Sums[28] = d + detmath.Tan(a*b) - detmath.Atan(c*d)

	sin, cos = detmath.Sincos(a * b)
	r.Sums[29] = d + sin - cos

	r.Ints[0] = detmath.ToInt64(a * b)
	r.Ints[1] = int64(detmath.ToInt32(a * b))
	r.Ints[2] = int64(detmath.ToUint32(c * d))
	r.Ints[3] = int64(detmath.ToUint64(c*d) >> 1)

	r.Fixed[0] = fixed.FromFloat64(a * b)
	r.Fixed[1] = fixed.FromFloat64(c * d)

	return r
}
