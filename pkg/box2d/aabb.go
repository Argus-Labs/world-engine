// Ported to Go from Box2D v3.2.0 (https://github.com/erincatto/box2d) — file src/aabb.c, src/aabb.h.

package box2d

// IsValidAABB reports whether the AABB is well formed and free of NaN/inf
// (upstream b2IsValidAABB).
func IsValidAABB(a AABB) bool {
	d := Sub(a.UpperBound, a.LowerBound)
	valid := d.X >= 0.0 && d.Y >= 0.0
	valid = valid && IsValidVec2(a.LowerBound) && IsValidVec2(a.UpperBound)

	return valid
}

// perimeter returns the surface area of an AABB, i.e. the perimeter length
// (upstream b2Perimeter).
func perimeter(a AABB) float64 {
	wx := a.UpperBound.X - a.LowerBound.X
	wy := a.UpperBound.Y - a.LowerBound.Y

	return 2.0 * (wx + wy)
}

// enlargeAABB enlarges a to contain b and reports whether the AABB grew
// (upstream b2EnlargeAABB).
func enlargeAABB(a *AABB, b AABB) bool {
	changed := false

	if b.LowerBound.X < a.LowerBound.X {
		a.LowerBound.X = b.LowerBound.X
		changed = true
	}

	if b.LowerBound.Y < a.LowerBound.Y {
		a.LowerBound.Y = b.LowerBound.Y
		changed = true
	}

	if a.UpperBound.X < b.UpperBound.X {
		a.UpperBound.X = b.UpperBound.X
		changed = true
	}

	if a.UpperBound.Y < b.UpperBound.Y {
		a.UpperBound.Y = b.UpperBound.Y
		changed = true
	}

	return changed
}
