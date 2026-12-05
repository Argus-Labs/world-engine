package detmath

import "math"

const (
	// nanBits is the canonical quiet NaN: positive sign, quiet bit set, empty payload. It is the
	// NaN arm64 generates; amd64 generates the same pattern with the sign bit set.
	nanBits = 0x7FF8000000000000
	// nanBits32 is the same NaN as a float32, and what converting nanBits to float32 gives.
	nanBits32 = 0x7FC00000
)

// NaN returns the canonical NaN, bits 0x7FF8000000000000. Every NaN this package returns is this
// one, whatever NaN went in.
func NaN() float64 { return math.Float64frombits(nanBits) }

// Canonical returns x, with any NaN replaced by the canonical [NaN].
//
// A NaN's sign and payload depend on the instruction that produced it and on the architecture, so
// state that is hashed or put on the wire as raw bits must pass through here first: otherwise two
// machines that agree on every number still disagree on the bytes.
func Canonical(x float64) float64 {
	if math.IsNaN(x) {
		return NaN()
	}

	return x
}

// Canonical32 is [Canonical] for float32. Its NaN has bits 0x7FC00000.
func Canonical32(x float32) float32 {
	if x != x { // the NaN test, with no widening to float64
		return math.Float32frombits(nanBits32)
	}

	return x
}
