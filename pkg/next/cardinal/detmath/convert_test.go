package detmath_test

import (
	"math"
	"math/big"
	"testing"

	"github.com/argus-labs/world-engine/pkg/next/cardinal/detmath"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// truncated returns x truncated toward zero and clamped to [lo, hi], computed exactly. NaN gives
// 0: that is the rule the conversions document.
func truncated(x float64, lo, hi *big.Int) *big.Int {
	switch {
	case math.IsNaN(x):
		return new(big.Int)
	case math.IsInf(x, 1):
		return hi
	case math.IsInf(x, -1):
		return lo
	}

	whole, _ := new(big.Float).SetFloat64(x).Int(nil) // Int truncates toward zero

	switch {
	case whole.Cmp(hi) > 0:
		return hi
	case whole.Cmp(lo) < 0:
		return lo
	default:
		return whole
	}
}

func TestConversionsMatchExactArithmetic(t *testing.T) {
	t.Parallel()

	var (
		zero      = new(big.Int)
		minInt64  = big.NewInt(math.MinInt64)
		maxInt64  = big.NewInt(math.MaxInt64)
		minInt32  = big.NewInt(math.MinInt32)
		maxInt32  = big.NewInt(math.MaxInt32)
		maxUint64 = new(big.Int).SetUint64(math.MaxUint64)
		maxUint32 = big.NewInt(math.MaxUint32)
	)

	for _, x := range conversionInputs(accuracyRandom) {
		require.Equal(t, truncated(x, minInt64, maxInt64).Int64(), detmath.ToInt64(x), "ToInt64(%v)", x)
		require.Equal(t, truncated(x, minInt32, maxInt32).Int64(), int64(detmath.ToInt32(x)), "ToInt32(%v)", x)
		require.Equal(t, truncated(x, zero, maxUint64).Uint64(), detmath.ToUint64(x), "ToUint64(%v)", x)
		require.Equal(t, truncated(x, zero, maxUint32).Uint64(), uint64(detmath.ToUint32(x)), "ToUint32(%v)", x)
	}
}

// TestConversionEdges pins the inputs where amd64 and arm64 disagree on a plain Go conversion.
func TestConversionEdges(t *testing.T) {
	t.Parallel()

	inf, negInf := math.Inf(1), math.Inf(-1)
	nans := nanInputs()

	for _, nan := range nans {
		assert.Equal(t, int64(0), detmath.ToInt64(nan))
		assert.Equal(t, int32(0), detmath.ToInt32(nan))
		assert.Equal(t, uint64(0), detmath.ToUint64(nan))
		assert.Equal(t, uint32(0), detmath.ToUint32(nan))
	}

	assert.Equal(t, int64(math.MaxInt64), detmath.ToInt64(inf))
	assert.Equal(t, int64(math.MinInt64), detmath.ToInt64(negInf))
	assert.Equal(t, int64(math.MaxInt64), detmath.ToInt64(1<<63))
	assert.Equal(t, int64(math.MaxInt64), detmath.ToInt64(1e300))
	assert.Equal(t, int64(math.MinInt64), detmath.ToInt64(-(1 << 63)))
	assert.Equal(t, int64(math.MinInt64), detmath.ToInt64(-1e300))
	assert.Equal(t, int64(1)<<62, detmath.ToInt64(1<<62))
	assert.Equal(t, int64(math.MaxInt64-1023), detmath.ToInt64(math.Nextafter(1<<63, 0)))

	assert.Equal(t, int32(math.MaxInt32), detmath.ToInt32(inf))
	assert.Equal(t, int32(math.MinInt32), detmath.ToInt32(negInf))
	assert.Equal(t, int32(math.MaxInt32), detmath.ToInt32(1<<31))
	assert.Equal(t, int32(math.MaxInt32), detmath.ToInt32(1<<31-0.5))
	assert.Equal(t, int32(math.MaxInt32-1), detmath.ToInt32(1<<31-1.5))
	assert.Equal(t, int32(math.MinInt32), detmath.ToInt32(-(1 << 31)))
	assert.Equal(t, int32(math.MinInt32), detmath.ToInt32(-(1<<31)-0.5))
	assert.Equal(t, int32(math.MinInt32), detmath.ToInt32(-(1<<31)-1))
	assert.Equal(t, int32(math.MinInt32+1), detmath.ToInt32(-(1<<31)+1))

	assert.Equal(t, uint64(math.MaxUint64), detmath.ToUint64(inf))
	assert.Equal(t, uint64(0), detmath.ToUint64(negInf))
	assert.Equal(t, uint64(math.MaxUint64), detmath.ToUint64(1<<64))
	assert.Equal(t, uint64(1)<<63, detmath.ToUint64(1<<63))
	assert.Equal(t, uint64(math.MaxUint64-2047), detmath.ToUint64(math.Nextafter(1<<64, 0)))
	assert.Equal(t, uint64(0), detmath.ToUint64(-1))
	assert.Equal(t, uint64(0), detmath.ToUint64(-0.999))
	assert.Equal(t, uint64(0), detmath.ToUint64(math.Copysign(0, -1)))

	assert.Equal(t, uint32(math.MaxUint32), detmath.ToUint32(inf))
	assert.Equal(t, uint32(0), detmath.ToUint32(negInf))
	assert.Equal(t, uint32(math.MaxUint32), detmath.ToUint32(1<<32))
	assert.Equal(t, uint32(math.MaxUint32), detmath.ToUint32(1<<32-0.5))
	assert.Equal(t, uint32(0), detmath.ToUint32(-5))

	// Truncation is toward zero, as in a Go conversion.
	assert.Equal(t, int64(2), detmath.ToInt64(2.9))
	assert.Equal(t, int64(-2), detmath.ToInt64(-2.9))
	assert.Equal(t, int32(0), detmath.ToInt32(-0.9))
	assert.Equal(t, uint32(7), detmath.ToUint32(7.999))
}

func TestCanonical(t *testing.T) {
	t.Parallel()

	const canonicalNaN32 = 0x7FC00000

	for _, x := range nanSweep(accuracyRandom) {
		got := math.Float64bits(detmath.Canonical(x))
		if math.IsNaN(x) {
			require.Equal(t, uint64(canonicalNaN), got, "Canonical(%#x)", math.Float64bits(x))
		} else {
			require.Equal(t, math.Float64bits(x), got, "Canonical must not touch %v", x)
		}

		narrow := math.Float32frombits(uint32(math.Float64bits(x) >> 32))

		got32 := math.Float32bits(detmath.Canonical32(narrow))
		if narrow != narrow { // the NaN test for a float32
			require.Equal(t, uint32(canonicalNaN32), got32, "Canonical32(%#x)", math.Float32bits(narrow))
		} else {
			require.Equal(t, math.Float32bits(narrow), got32, "Canonical32 must not touch %v", narrow)
		}
	}

	// Narrowing the canonical NaN gives the canonical float32 NaN, and widening gives it back.
	assert.Equal(t, uint32(canonicalNaN32), math.Float32bits(float32(detmath.NaN())))
	assert.Equal(t, uint64(canonicalNaN), math.Float64bits(float64(math.Float32frombits(canonicalNaN32))))
	assert.Equal(t, math.Float64bits(math.Copysign(0, -1)), math.Float64bits(detmath.Canonical(math.Copysign(0, -1))))
}
