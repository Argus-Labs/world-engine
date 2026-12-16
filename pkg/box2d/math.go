// Ported to Go from Box2D v3.2.0 (https://github.com/erincatto/box2d) — file include/box2d/math_functions.h.

package box2d

import "math"

// Pi matches the upstream B2_PI decimal literal (not [math.Pi]) so ported
// expressions stay diffable against the C source.
//
// DELIBERATE DEVIATION: upstream writes `3.14159265359f`, a float32 literal
// that actually evaluates to 3.14159274101257324; this float64 constant keeps
// the decimal value, which is closer to real pi. Angle wrapping therefore
// differs from the C by ~1.75e-7 per full turn.
const Pi = 3.14159265359

// Vec2 is a 2D vector. It can represent a point or a free vector.
type Vec2 struct {
	X, Y float64
}

// CosSin is a cosine and sine pair produced by ComputeCosSin.
type CosSin struct {
	Cosine, Sine float64
}

// Rot is a 2D rotation, similar to using a complex number for rotation.
type Rot struct {
	C, S float64
}

// Transform is a 2D rigid transform.
type Transform struct {
	P Vec2
	Q Rot
}

// Mat22 is a 2-by-2 matrix stored as columns.
type Mat22 struct {
	CX, CY Vec2
}

// AABB is an axis-aligned bounding box.
type AABB struct {
	LowerBound, UpperBound Vec2
}

// Identity and zero values (upstream b2Vec2_zero, b2Rot_identity, ...).
// Treat as read-only.
var (
	Vec2Zero          = Vec2{}
	RotIdentity       = Rot{C: 1.0}
	TransformIdentity = Transform{Q: Rot{C: 1.0}}
	Mat22Zero         = Mat22{}
)

// minInt returns the minimum of two integers (upstream b2MinInt).
func minInt(a, b int) int {
	if a < b {
		return a
	}

	return b
}

// maxInt returns the maximum of two integers (upstream b2MaxInt).
func maxInt(a, b int) int {
	if a > b {
		return a
	}

	return b
}

// minFloat returns the minimum of two floats (upstream b2MinFloat).
// NOTE: deliberately NOT the min builtin — C's ternary returns b when the
// comparison involves NaN, while Go's builtin propagates NaN.
func minFloat(a, b float64) float64 {
	if a < b {
		return a
	}

	return b
}

// maxFloat returns the maximum of two floats (upstream b2MaxFloat).
func maxFloat(a, b float64) float64 {
	if a > b {
		return a
	}

	return b
}

// absFloat returns the absolute value of a float (upstream b2AbsFloat).
func absFloat(a float64) float64 {
	if a < 0 {
		return -a
	}

	return a
}

// clampFloat clamps a float between a lower and upper bound (upstream b2ClampFloat).
func clampFloat(a, lower, upper float64) float64 {
	if a < lower {
		return lower
	}

	if a > upper {
		return upper
	}

	return a
}

// Dot returns the vector dot product.
func Dot(a, b Vec2) float64 {
	return a.X*b.X + a.Y*b.Y
}

// Cross returns the 2D vector cross product (a scalar).
func Cross(a, b Vec2) float64 {
	// Round both products so equal terms cancel exactly. Rounding just one
	// can make a matrix with identical columns appear invertible.
	return float64(a.X*b.Y) - float64(a.Y*b.X)
}

// CrossVS returns the cross product of a vector and a scalar (a vector).
func CrossVS(v Vec2, s float64) Vec2 {
	return Vec2{s * v.Y, -s * v.X}
}

// CrossSV returns the cross product of a scalar and a vector (a vector).
func CrossSV(s float64, v Vec2) Vec2 {
	return Vec2{-s * v.Y, s * v.X}
}

// LeftPerp returns a left-pointing perpendicular vector, equivalent to CrossSV(1, v).
func LeftPerp(v Vec2) Vec2 {
	return Vec2{-v.Y, v.X}
}

// RightPerp returns a right-pointing perpendicular vector, equivalent to CrossVS(v, 1).
func RightPerp(v Vec2) Vec2 {
	return Vec2{v.Y, -v.X}
}

// Add returns a + b.
func Add(a, b Vec2) Vec2 {
	return Vec2{a.X + b.X, a.Y + b.Y}
}

// Sub returns a - b.
func Sub(a, b Vec2) Vec2 {
	return Vec2{a.X - b.X, a.Y - b.Y}
}

// Neg returns -a.
func Neg(a Vec2) Vec2 {
	return Vec2{-a.X, -a.Y}
}

// Lerp returns the linear interpolation (1-t)*a + t*b.
func Lerp(a, b Vec2, t float64) Vec2 {
	omt := 1.0 - t
	return Vec2{omt*a.X + t*b.X, omt*a.Y + t*b.Y}
}

// MulSV returns the product of a scalar and a vector.
func MulSV(s float64, v Vec2) Vec2 {
	return Vec2{s * v.X, s * v.Y}
}

// MulAdd returns a + s*b.
func MulAdd(a Vec2, s float64, b Vec2) Vec2 {
	return Vec2{a.X + s*b.X, a.Y + s*b.Y}
}

// MulSub returns a - s*b.
func MulSub(a Vec2, s float64, b Vec2) Vec2 {
	return Vec2{a.X - s*b.X, a.Y - s*b.Y}
}

// Abs returns the component-wise absolute vector.
func Abs(a Vec2) Vec2 {
	return Vec2{absFloat(a.X), absFloat(a.Y)}
}

// Min returns the component-wise minimum vector.
func Min(a, b Vec2) Vec2 {
	return Vec2{minFloat(a.X, b.X), minFloat(a.Y, b.Y)}
}

// Max returns the component-wise maximum vector.
func Max(a, b Vec2) Vec2 {
	return Vec2{maxFloat(a.X, b.X), maxFloat(a.Y, b.Y)}
}

// Length returns the length (norm) of the vector.
func Length(v Vec2) float64 {
	return math.Sqrt(LengthSquared(v))
}

// Distance returns the distance between two points.
func Distance(a, b Vec2) float64 {
	return Length(Sub(b, a))
}

// Normalize converts a vector into a unit vector if possible, otherwise
// returns the zero vector.
func Normalize(v Vec2) Vec2 {
	unit, _ := GetLengthAndNormalize(v)
	return unit
}

// IsNormalized reports whether norm(a) == 1 within tolerance.
func IsNormalized(a Vec2) bool {
	aa := Dot(a, a)
	return absFloat(1.0-aa) < 100.0*epsilon
}

// GetLengthAndNormalize returns the unit vector of v (or the zero vector) and
// the length of v (upstream b2GetLengthAndNormalize with an out parameter).
func GetLengthAndNormalize(v Vec2) (Vec2, float64) {
	length := Length(v)
	if length < epsilon {
		return Vec2{}, length
	}

	invLength := 1.0 / length

	return Vec2{invLength * v.X, invLength * v.Y}, length
}

// NormalizeRot normalizes a rotation.
func NormalizeRot(q Rot) Rot {
	mag := math.Sqrt(q.S*q.S + q.C*q.C)

	invMag := 0.0
	if mag > 0.0 {
		invMag = 1.0 / mag
	}

	return Rot{q.C * invMag, q.S * invMag}
}

// IntegrateRotation integrates a rotation from an angular displacement in
// radians and renormalizes.
func IntegrateRotation(q1 Rot, deltaAngle float64) Rot {
	// dc/dt = -omega * sin(t)
	// ds/dt = omega * cos(t)
	// c2 = c1 - omega * h * s1
	// s2 = s1 + omega * h * c1
	return NormalizeRot(Rot{q1.C - deltaAngle*q1.S, q1.S + deltaAngle*q1.C})
}

// LengthSquared returns the squared length of the vector.
func LengthSquared(v Vec2) float64 {
	return Dot(v, v)
}

// DistanceSquared returns the squared distance between two points.
func DistanceSquared(a, b Vec2) float64 {
	return LengthSquared(Sub(b, a))
}

// MakeRot makes a rotation from an angle in radians.
func MakeRot(radians float64) Rot {
	cs := ComputeCosSin(radians)
	return Rot{cs.Cosine, cs.Sine}
}

// IsNormalizedRot reports whether the rotation is normalized.
func IsNormalizedRot(q Rot) bool {
	// Larger tolerance due to failure on mingw 32-bit (kept from upstream).
	qq := q.S*q.S + q.C*q.C
	return 1.0-0.0006 < qq && qq < 1.0+0.0006
}

// InvertRot returns the inverse of a rotation.
func InvertRot(a Rot) Rot {
	return Rot{a.C, -a.S}
}

// NLerp returns the normalized linear interpolation of two rotations.
func NLerp(q1, q2 Rot, t float64) Rot {
	omt := 1.0 - t

	return NormalizeRot(Rot{
		omt*q1.C + t*q2.C,
		omt*q1.S + t*q2.S,
	})
}

// ComputeAngularVelocity computes the angular velocity necessary to rotate
// between two rotations over a given time (invH is the inverse time step).
func ComputeAngularVelocity(q1, q2 Rot, invH float64) float64 {
	// omega * h = s2 * c1 - c2 * s1 = sin(a2 - a1) ~= a2 - a1 for small delta
	return invH * InvMulRot(q1, q2).S
}

// RotGetAngle returns the angle in radians in the range [-pi, pi].
func RotGetAngle(q Rot) float64 {
	return Atan2(q.S, q.C)
}

// MulRot multiplies two rotations: q * r.
func MulRot(q, r Rot) Rot {
	// s(q + r) = qs * rc + qc * rs
	// c(q + r) = qc * rc - qs * rs
	return Rot{
		S: q.S*r.C + q.C*r.S,
		C: q.C*r.C - q.S*r.S,
	}
}

// InvMulRot transpose-multiplies two rotations: inv(a) * b. This rotates a
// vector local in frame b into a vector local in frame a.
func InvMulRot(a, b Rot) Rot {
	u, v := Vec2{a.C, a.S}, Vec2{b.C, b.S}

	return Rot{
		S: Cross(u, v),
		C: Dot(u, v),
	}
}

// RelativeAngle returns the relative angle between a and b.
func RelativeAngle(a, b Rot) float64 {
	return RotGetAngle(InvMulRot(a, b))
}

// UnwindAngle converts any angle into the range [-pi, pi].
func UnwindAngle(radians float64) float64 {
	return math.Remainder(radians, 2.0*Pi)
}

// RotateVector rotates a vector.
func RotateVector(q Rot, v Vec2) Vec2 {
	return Vec2{q.C*v.X - q.S*v.Y, q.S*v.X + q.C*v.Y}
}

// InvRotateVector inverse-rotates a vector.
func InvRotateVector(q Rot, v Vec2) Vec2 {
	return Vec2{q.C*v.X + q.S*v.Y, q.C*v.Y - q.S*v.X}
}

// TransformPoint transforms a point (e.g. local space to world space).
func TransformPoint(t Transform, p Vec2) Vec2 {
	return Add(RotateVector(t.Q, p), t.P)
}

// InvTransformPoint inverse-transforms a point (e.g. world space to local space).
func InvTransformPoint(t Transform, p Vec2) Vec2 {
	return InvRotateVector(t.Q, Sub(p, t.P))
}

// InvMulTransforms creates a transform that converts a local point in frame B
// to a local point in frame A.
//
//	v2 = A.q' * (B.q * v1 + B.p - A.p)
//	   = A.q' * B.q * v1 + A.q' * (B.p - A.p)
func InvMulTransforms(a, b Transform) Transform {
	return Transform{
		Q: InvMulRot(a.Q, b.Q),
		P: InvRotateVector(a.Q, Sub(b.P, a.P)),
	}
}

// MulMV multiplies a 2-by-2 matrix by a 2D vector.
func MulMV(a Mat22, v Vec2) Vec2 {
	return Vec2{
		a.CX.X*v.X + a.CY.X*v.Y,
		a.CX.Y*v.X + a.CY.Y*v.Y,
	}
}

// GetInverse22 returns the inverse of a 2-by-2 matrix.
func GetInverse22(m Mat22) Mat22 {
	det := Cross(m.CX, m.CY)
	if det != 0.0 {
		det = 1.0 / det
	}

	return Mat22{
		CX: Vec2{det * m.CY.Y, -det * m.CX.Y},
		CY: Vec2{-det * m.CY.X, det * m.CX.X},
	}
}

// Solve22 solves A * x = b, where b is a column vector. This is more
// efficient than computing the inverse in one-shot cases.
func Solve22(m Mat22, b Vec2) Vec2 {
	det := Cross(m.CX, m.CY)
	if det != 0.0 {
		det = 1.0 / det
	}

	return Vec2{
		det * Cross(b, m.CY),
		det * Cross(m.CX, b),
	}
}

// AABBContains reports whether a fully contains b.
func AABBContains(a, b AABB) bool {
	s := true
	s = s && a.LowerBound.X <= b.LowerBound.X
	s = s && a.LowerBound.Y <= b.LowerBound.Y
	s = s && b.UpperBound.X <= a.UpperBound.X
	s = s && b.UpperBound.Y <= a.UpperBound.Y

	return s
}

// AABBCenter returns the center of the AABB.
func AABBCenter(a AABB) Vec2 {
	return Vec2{0.5 * (a.LowerBound.X + a.UpperBound.X), 0.5 * (a.LowerBound.Y + a.UpperBound.Y)}
}

// AABBExtents returns the extents (half-widths) of the AABB.
func AABBExtents(a AABB) Vec2 {
	return Vec2{0.5 * (a.UpperBound.X - a.LowerBound.X), 0.5 * (a.UpperBound.Y - a.LowerBound.Y)}
}

// AABBUnion returns the union of two AABBs.
func AABBUnion(a, b AABB) AABB {
	var c AABB

	c.LowerBound.X = minFloat(a.LowerBound.X, b.LowerBound.X)
	c.LowerBound.Y = minFloat(a.LowerBound.Y, b.LowerBound.Y)
	c.UpperBound.X = maxFloat(a.UpperBound.X, b.UpperBound.X)
	c.UpperBound.Y = maxFloat(a.UpperBound.Y, b.UpperBound.Y)

	return c
}

// AABBOverlaps reports whether a and b overlap.
func AABBOverlaps(a, b AABB) bool {
	return !(b.LowerBound.X > a.UpperBound.X || b.LowerBound.Y > a.UpperBound.Y ||
		a.LowerBound.X > b.UpperBound.X || a.LowerBound.Y > b.UpperBound.Y)
}

// MakeAABB computes the bounding box of an array of points inflated by radius.
func MakeAABB(points []Vec2, radius float64) AABB {
	assert(len(points) > 0)

	a := AABB{points[0], points[0]}
	for i := 1; i < len(points); i++ {
		a.LowerBound = Min(a.LowerBound, points[i])
		a.UpperBound = Max(a.UpperBound, points[i])
	}

	r := Vec2{radius, radius}
	a.LowerBound = Sub(a.LowerBound, r)
	a.UpperBound = Add(a.UpperBound, r)

	return a
}

// SpringDamper is a one-dimensional mass-spring-damper simulation. It returns
// the new velocity given the position and time step. The new position is then
// position += timeStep * newVelocity. This drives towards a zero position
// with a stable implicit solution that needs no transcendental functions.
func SpringDamper(hertz, dampingRatio, position, velocity, timeStep float64) float64 {
	omega := 2.0 * Pi * hertz
	omegaH := omega * timeStep
	num := velocity - omega*omegaH*position
	den := 1.0 + 2.0*dampingRatio*omegaH + omegaH*omegaH

	return num / den
}
