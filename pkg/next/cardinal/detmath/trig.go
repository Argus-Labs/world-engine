// The approximations in this file are ported from Box2D v3.2.0 (https://github.com/erincatto/box2d),
// file src/math_functions.c, by way of this repository's Go port in pkg/box2d/math_trig.go.
// Copyright (c) 2019 Erin Catto, MIT License; see LICENSE in this directory.
//
// Changes from that port: NaN and infinite arguments are handled before any arithmetic, and
// results are rounded before they are returned. On finite arguments the results are bit-identical
// to pkg/box2d.

package detmath

import "math"

// boxPi is Box2D's B2_PI decimal literal, not [math.Pi]. The approximations were tuned around it,
// and using it keeps results equal to the physics engine's.
const boxPi = 3.14159265359

// mulAdd returns a*b + c with the product and the addend rounded, so nothing can be fused.
func mulAdd(a, b, c float64) float64 { return float64(a*b) + float64(c) }

// dot2 returns a*b + c*d with both products rounded.
func dot2(a, b, c, d float64) float64 { return float64(a*b) + float64(c*d) }

// absFloat is Box2D's b2AbsFloat. Unlike [math.Abs] it leaves a negative zero as it is, which
// the port keeps so that results match the physics engine's on every input.
func absFloat(a float64) float64 {
	if a < 0 {
		return -a
	}

	return a
}

// Sin returns an approximate sine of x radians.
//
// It is within 0.0017 of [math.Sin] for |x| up to 1e8, which is an angle error of at most 0.0017
// radians (0.097 degrees). The error is absolute, not relative: Sin(0.001) is 0.0010185, 1.9%
// high, and a negative x closer to zero than about 2e-16 gives -0. Sin(x)² + Cos(x)² is 1 to
// within rounding for every x.
//
// The angle is first reduced by an exact remainder, but modulo Box2D's pi, which is 2.07e-13
// larger than pi. Past 1e8 that adds a drift of 6.6e-14 radians per unit of x to the error, and
// by 1e13 the result has nothing to do with the true sine. It is still deterministic.
//
// Sin of NaN or of an infinity is [NaN].
func Sin(x float64) float64 {
	sine, _ := Sincos(x)

	return sine
}

// Cos returns an approximate cosine of x radians, within 0.0017 of [math.Cos] for |x| up to 1e8.
// See [Sin] for the shape of the error.
//
// Cos of NaN or of an infinity is [NaN].
func Cos(x float64) float64 {
	_, cosine := Sincos(x)

	return cosine
}

// Sincos returns Sin(x) and Cos(x). It costs the same as either alone: the approximation computes
// both and scales them onto the unit circle.
//
// It is Bhāskara I's rational approximation, as Box2D uses it.
// https://en.wikipedia.org/wiki/Bh%C4%81skara_I%27s_sine_approximation_formula
func Sincos(x float64) (float64, float64) {
	// Remainder of an infinity is a NaN the hardware would generate, so stop before it.
	if math.IsNaN(x) || math.IsInf(x, 0) {
		return NaN(), NaN()
	}

	// The IEEE remainder is exact, so reducing the angle to [-pi, pi] costs no accuracy and has
	// one possible result, however large x is.
	x = math.Remainder(x, 2.0*boxPi)
	pi2 := boxPi * boxPi

	// The cosine formula needs an angle in [-pi/2, pi/2].
	var c float64

	switch {
	case x < -0.5*boxPi:
		y := x + boxPi
		y2 := float64(y * y)
		c = -(pi2 - float64(4.0*y2)) / (pi2 + y2)
	case x > 0.5*boxPi:
		y := x - boxPi
		y2 := float64(y * y)
		c = -(pi2 - float64(4.0*y2)) / (pi2 + y2)
	default:
		y2 := float64(x * x)
		c = (pi2 - float64(4.0*y2)) / (pi2 + y2)
	}

	// The sine formula needs an angle in [0, pi].
	var s float64

	if x < 0.0 {
		y := x + boxPi
		s = -float64(16.0*y) * (boxPi - y) / (float64(5.0*pi2) - float64(float64(4.0*y)*(boxPi-y)))
	} else {
		s = float64(16.0*x) * (boxPi - x) / (float64(5.0*pi2) - float64(float64(4.0*x)*(boxPi-x)))
	}

	mag := math.Sqrt(dot2(s, s, c, c))

	invMag := 0.0
	if mag > 0.0 {
		invMag = 1.0 / mag
	}

	return float64(s * invMag), float64(c * invMag)
}

// Atan2 returns an approximate angle of the point (x, y) in radians, in [-pi, pi].
//
// It is within 0.00004 radians (0.0023 degrees) of [math.Atan2], measured around the circle. It
// differs from [math.Atan2] at the edges:
//
//   - Atan2(±0, ±0) is 0 for all four sign combinations.
//   - The sign of a zero y is ignored on the negative x axis: Atan2(-0, x) is +pi there, where
//     [math.Atan2] returns -pi. The two are the same angle.
//   - The values returned for the axes are the approximation's own, so Atan2(1, 0) is
//     1.57079637 and Atan2(0, -1) is 3.14159274, not the float64 nearest to pi/2 and pi.
//
// An infinite argument is treated as the limit: the angle of the axis it points along, or of the
// diagonal when both are infinite. Atan2 with a NaN argument is [NaN].
//
// It is a minimax polynomial for atan on [0, 1], as Box2D uses it. The constants, pi and pi/2
// included, are float32 roundings and are kept as upstream wrote them.
// https://stackoverflow.com/questions/46210708
func Atan2(y, x float64) float64 {
	y, x = float64(y), float64(x)

	if math.IsNaN(y) || math.IsNaN(x) {
		return NaN()
	}

	if x == 0.0 && y == 0.0 {
		return 0.0
	}

	ax, ay := absFloat(x), absFloat(y)

	mx, mn := ay, ax
	if ax > ay {
		mx, mn = ax, ay
	}

	// Two infinities would divide to a NaN. Their ratio in the limit is 1: the diagonal.
	a := 1.0
	if !math.IsInf(mn, 0) {
		a = mn / mx
	}

	// Minimax polynomial approximation to atan(a) on [0, 1].
	s := a * a
	c := s * a
	q := s * s
	r := mulAdd(0.024840285, q, 0.18681418)
	t := -float64(0.094097948*q) - 0.33213072
	r = mulAdd(r, s, t)
	r = mulAdd(r, c, a)

	// Map to the full circle.
	if ay > ax {
		r = 1.57079637 - r
	}

	if x < 0 {
		r = 3.14159274 - r
	}

	if y < 0 {
		r = -r
	}

	return r
}
