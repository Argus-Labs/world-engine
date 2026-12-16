// Ported to Go from Box2D v3.2.0 (https://github.com/erincatto/box2d) — file src/math_functions.c.

package box2d

import "math"

// epsilon mirrors upstream's use of FLT_EPSILON as a tolerance value. It is a
// tuning constant, not a precision artifact, so the float32 machine epsilon is
// kept even though this port computes in float64.
const epsilon = 1.19209290e-7 // FLT_EPSILON

// IsValidFloat reports whether a is a valid number (not NaN or infinity).
func IsValidFloat(a float64) bool {
	if math.IsNaN(a) {
		return false
	}

	if math.IsInf(a, 0) {
		return false
	}

	return true
}

// IsValidVec2 reports whether v is a valid vector (not NaN or infinity).
func IsValidVec2(v Vec2) bool {
	if math.IsNaN(v.X) || math.IsNaN(v.Y) {
		return false
	}

	if math.IsInf(v.X, 0) || math.IsInf(v.Y, 0) {
		return false
	}

	return true
}

// IsValidRotation reports whether q is a valid, normalized rotation.
func IsValidRotation(q Rot) bool {
	if math.IsNaN(q.S) || math.IsNaN(q.C) {
		return false
	}

	if math.IsInf(q.S, 0) || math.IsInf(q.C, 0) {
		return false
	}

	return IsNormalizedRot(q)
}

// IsValidTransform reports whether t is a valid transform with a normalized
// rotation.
func IsValidTransform(t Transform) bool {
	if !IsValidVec2(t.P) {
		return false
	}

	return IsValidRotation(t.Q)
}

// Atan2 returns the angle of (x, y) in radians in the range [-pi, pi].
func Atan2(y, x float64) float64 {
	return math.Atan2(y, x)
}

// ComputeCosSin returns the cosine and sine of an angle in radians.
func ComputeCosSin(radians float64) CosSin {
	s, c := math.Sincos(radians)
	return CosSin{Cosine: c, Sine: s}
}
