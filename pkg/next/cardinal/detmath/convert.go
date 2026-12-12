package detmath

import "math"

// The bounds below are exact float64 values: powers of two, or integers below 2^53.
const (
	twoP31 = 1 << 31
	twoP32 = 1 << 32
	twoP63 = 1 << 63
	twoP64 = 1 << 64
)

// ToInt64 converts x to an int64, truncating toward zero like a Go conversion. Unlike a Go
// conversion it is defined for every input, and the same on every architecture: values at or
// beyond the range saturate to [math.MaxInt64] or [math.MinInt64], and NaN gives 0.
func ToInt64(x float64) int64 {
	switch {
	case math.IsNaN(x):
		return 0
	case x >= twoP63:
		return math.MaxInt64
	case x <= -twoP63:
		return math.MinInt64
	}

	return int64(x) //cardinal:allow floatconv x is inside the int64 range here
}

// ToInt32 converts x to an int32, truncating toward zero. Values beyond the range saturate to
// [math.MaxInt32] or [math.MinInt32], and NaN gives 0.
func ToInt32(x float64) int32 {
	switch {
	case math.IsNaN(x):
		return 0
	case x >= twoP31:
		return math.MaxInt32
	case x <= -twoP31-1:
		return math.MinInt32
	}

	// Everything left truncates to a value inside the range, -2147483648.5 included.
	return int32(x) //cardinal:allow floatconv x truncates to a value inside the int32 range here
}

// ToUint64 converts x to a uint64, truncating toward zero. Negative values give 0, values at or
// beyond 2^64 give [math.MaxUint64], and NaN gives 0.
func ToUint64(x float64) uint64 {
	switch {
	case math.IsNaN(x), x <= -1:
		return 0
	case x >= twoP64:
		return math.MaxUint64
	}

	return uint64(x) //cardinal:allow floatconv x truncates to a value inside the uint64 range here
}

// ToUint32 converts x to a uint32, truncating toward zero. Negative values give 0, values at or
// beyond 2^32 give [math.MaxUint32], and NaN gives 0.
func ToUint32(x float64) uint32 {
	switch {
	case math.IsNaN(x), x <= -1:
		return 0
	case x >= twoP32:
		return math.MaxUint32
	}

	return uint32(x) //cardinal:allow floatconv x truncates to a value inside the uint32 range here
}
