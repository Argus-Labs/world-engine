// Package floatconv is the fixture of the floatconv analyzer.
package floatconv

import "time"

// Ticks is a named integer type.
type Ticks uint32

// Meters is a named float type.
type Meters float64

func floatToInteger(f float64, g float32, m Meters) int {
	a := int(f)                  // want `conversion from float64 to int differs between architectures for NaN and out-of-range values`
	b := int64(f)                // want `conversion from float64 to int64 differs between architectures`
	c := uint32(g)               // want `conversion from float32 to uint32 differs between architectures`
	d := uint8(f)                // want `conversion from float64 to uint8 differs between architectures`
	e := Ticks(f)                // want `conversion from float64 to floatconv\.Ticks differs between architectures`
	h := int32(m)                // want `conversion from floatconv\.Meters to int32 differs between architectures`
	i := time.Duration(f * 1e9)  // want `conversion from float64 to time\.Duration differs between architectures`
	j := uint64(f) + uint64(g*2) // want `conversion from float64 to uint64` `conversion from float32 to uint64`
	k := uintptr(f)              // want `conversion from float64 to uintptr differs between architectures`
	l := int16((f))              // want `conversion from float64 to int16 differs between architectures`

	return a + int(b) + int(c) + int(d) + int(e) + int(h) + int(i) + int(j) + int(k) + int(l)
}

// None of these is a float-to-integer conversion of a run-time value: no diagnostics.
func fine(f float64, g float32, n int, u uint8) float64 {
	const half = 0.5

	a := float64(n) + float64(u) // integer to float is exact or correctly rounded
	b := float32(f)              // float to float rounds the same everywhere
	c := float64(g) + float64(Meters(f))
	d := int64(n) + int64(u) // integer to integer
	e := int(2.0) + int(half*4)
	h := Ticks(n)
	i := complex(f, f)

	return a + float64(b) + c + float64(d) + float64(e) + float64(h) + real(i)
}

// A type parameter is reported when its type set makes the conversion a float-to-integer one for
// some instantiation.
func generic[F ~float32 | ~float64, I ~int | ~int64](f F) I {
	return I(f) // want `conversion from F to I differs between architectures`
}

type number interface {
	~int | ~float64
}

func mixed[N number](n N) int64 {
	return int64(n) // want `conversion from N to int64 differs between architectures`
}

func integersOnly[I ~int | ~int64, J ~int32 | ~uint8](i I) J {
	return J(i)
}

func floatsOnly[F ~float32 | ~float64](f F) float64 {
	return float64(f)
}

// The escape hatch.
func allowed(f float64) int {
	if f != f || f < 0 || f > 1000 {
		return 0
	}

	return int(f) //cardinal:allow floatconv f is in [0, 1000] here
}

//cardinal:allow floatconv a display helper whose result never reaches state
func allowedFunction(f float64) int {
	return int(f)
}
