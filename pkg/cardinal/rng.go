package cardinal

import (
	"math/bits"
	"math/rand/v2"
)

const (
	pcgMulHi   = 2549297995355413924
	pcgMulLo   = 4865540595714422341
	pcgIncHi   = 6364136223846793005
	pcgIncLo   = 1442695040888963407
	pcgDXSMMul = 0xda942042e4dd58b5
)

// RNG is a deterministic, snapshottable pseudo-random number generator using PCG-DXSM (matching
// [math/rand/v2.PCG]). Because its state consists solely of two exported uint64 fields, it can be
// stored directly in a Singleton[cardinal.RNG] or per-entity Component[cardinal.RNG] and survives
// snapshots and crash restores bit-for-bit.
//
// The zero value RNG{} is immediately usable and deterministic; call NewRNG or Seed for an explicit
// seed. *RNG also implements [math/rand/v2.Source] so callers can pass it to [math/rand/v2.New].
type RNG struct {
	Hi uint64
	Lo uint64
}

var _ rand.Source = (*RNG)(nil)

// NewRNG returns an RNG initialized with the given 128-bit seed.
func NewRNG(seed1, seed2 uint64) RNG {
	return RNG{Hi: seed1, Lo: seed2}
}

// Seed resets r to the given 128-bit seed.
func (r *RNG) Seed(seed1, seed2 uint64) {
	r.Hi = seed1
	r.Lo = seed2
}

// Uint64 advances r and returns a uniformly distributed pseudo-random uint64.
func (r *RNG) Uint64() uint64 {
	hi, lo := bits.Mul64(r.Lo, pcgMulLo)
	hi += r.Hi*pcgMulLo + r.Lo*pcgMulHi
	lo, carry := bits.Add64(lo, pcgIncLo, 0)
	hi, _ = bits.Add64(hi, pcgIncHi, carry)
	r.Hi, r.Lo = hi, lo

	out := hi
	out ^= out >> 32
	out *= pcgDXSMMul
	out ^= out >> 48
	out *= lo | 1

	return out
}

// Uint64N returns a uniformly distributed pseudo-random uint64 in [0, n).
// Panics if n == 0.
func (r *RNG) Uint64N(n uint64) uint64 {
	if n == 0 {
		panic("cardinal: RNG.Uint64N: n must be > 0")
	}

	if n&(n-1) == 0 {
		return r.Uint64() & (n - 1)
	}

	// Lemire's nearly divisionless unbiased reduction (same algorithm as math/rand/v2).
	hi, lo := bits.Mul64(r.Uint64(), n)
	if lo < n {
		thresh := -n % n
		for lo < thresh {
			hi, lo = bits.Mul64(r.Uint64(), n)
		}
	}

	return hi
}

// IntN returns a uniformly distributed pseudo-random int in [0, n).
// Panics if n <= 0.
func (r *RNG) IntN(n int) int {
	if n <= 0 {
		panic("cardinal: RNG.IntN: n must be > 0")
	}

	return int(r.Uint64N(uint64(n))) //nolint:gosec // result is strictly < n which fits in int
}

// Int64N returns a uniformly distributed pseudo-random int64 in [0, n).
// Panics if n <= 0.
func (r *RNG) Int64N(n int64) int64 {
	if n <= 0 {
		panic("cardinal: RNG.Int64N: n must be > 0")
	}

	return int64(r.Uint64N(uint64(n))) //nolint:gosec // result is strictly < n which fits in int64
}

// Float64 returns a uniformly distributed pseudo-random float64 in [0.0, 1.0).
func (r *RNG) Float64() float64 {
	// 53 bits of precision matching math/rand/v2.Rand.Float64.
	return float64(r.Uint64()<<11>>11) / (1 << 53)
}

// Range returns a uniformly distributed pseudo-random int in [minVal, maxVal).
// Panics if maxVal <= minVal.
func (r *RNG) Range(minVal, maxVal int) int {
	if maxVal <= minVal {
		panic("cardinal: RNG.Range: max must be greater than min")
	}

	span := uint64(maxVal) - uint64(minVal) //nolint:gosec // handles full signed int span without overflow

	return int(uint64(minVal) + r.Uint64N(span)) //nolint:gosec // stays within [minVal, maxVal)
}

// Chance returns true with probability p in [0.0, 1.0]. Values <= 0 always return false; values >= 1
// always return true.
func (r *RNG) Chance(p float64) bool {
	if p <= 0 {
		return false
	}

	if p >= 1 {
		return true
	}

	return r.Float64() < p
}
