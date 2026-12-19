package physics

import "math"

const (
	defaultMaxSlides     = 3
	minSweepMoveDistance = 1e-4
)

type sweepState struct {
	cur          Vec2
	remain       Vec2
	originalMove Vec2
	lastNormal   Vec2
	hitAny       bool
}

// SweepMove moves a circle of radius from pos by delta, sliding along obstacles for up to
// maxSlides sweep iterations using a skinWidth clearance inset and a shallow-seam guard.
//
// It returns the final position, the outward surface normal of the last obstacle hit (zero when
// unobstructed), and whether any obstacle was hit. Values of maxSlides <= 0 default to 3 (1 stops
// at the first hit; 2+ slide along walls and corners). Negative skinWidth is treated as 0. Zero
// CategoryBits or MaskBits in filter default to all bits (^uint64(0)), so a zero [QueryFilter]
// sweeps against all solid shapes.
//
// Non-finite inputs, a negative radius, or a delta shorter than 1e-4 return (pos, Vec2{}, false).
// Like [Space.CircleSweep], SweepMove queries the world left by the last [Space.Step] or restore.
func (s *Space) SweepMove(
	pos, delta Vec2,
	radius, skinWidth float64,
	maxSlides int,
	filter QueryFilter,
) (Vec2, Vec2, bool) {
	if !validSweepInputs(pos, delta, radius, skinWidth) {
		return pos, Vec2{}, false
	}

	if skinWidth < 0 {
		skinWidth = 0
	}

	if maxSlides <= 0 {
		maxSlides = defaultMaxSlides
	}

	f := normalizeQueryFilter(filter)
	reducedRadius := max(0.0, radius-skinWidth)
	st := sweepState{
		cur:          pos,
		remain:       delta,
		originalMove: delta,
	}

	for range maxSlides {
		if !s.sweepIteration(&st, reducedRadius, skinWidth, &f) {
			break
		}
	}

	return st.cur, st.lastNormal, st.hitAny
}

func validSweepInputs(pos, delta Vec2, radius, skinWidth float64) bool {
	if !isFiniteVec(pos) || !isFiniteVec(delta) || !isFinite(radius) || radius < 0 || !isFinite(skinWidth) {
		return false
	}

	deltaLen := vecLen(delta)

	return isFinite(deltaLen) && deltaLen >= minSweepMoveDistance
}

func (s *Space) sweepIteration(
	st *sweepState,
	reducedRadius, skinWidth float64,
	filter *QueryFilter,
) bool {
	remDist := vecLen(st.remain)
	if !isFinite(remDist) || remDist < minSweepMoveDistance {
		return false
	}

	dir := vecScale(st.remain, 1.0/remDist)
	castDist := remDist + skinWidth

	castEnd := vecAdd(st.cur, vecScale(dir, castDist))
	if !isFinite(castDist) || !isFiniteVec(castEnd) {
		return false
	}

	hit, frac, outNormal := s.castSweep(st.cur, castEnd, reducedRadius, filter)
	if !hit {
		s.finishUnobstructedSweep(st, remDist, reducedRadius, skinWidth, filter)
		return false
	}

	st.hitAny = true
	st.lastNormal = outNormal

	safeDist := min(remDist, max(0.0, frac*castDist-skinWidth))
	if safeDist > minSweepMoveDistance {
		st.cur = vecAdd(st.cur, vecScale(dir, safeDist))
	}

	left := vecScale(st.remain, 1.0-safeDist/remDist)
	inward := vecScale(outNormal, -1.0)

	dot := vecDot(left, inward)
	if dot <= 0 {
		return false
	}

	slide := vecSub(left, vecScale(inward, dot))
	if vecLen(slide) < minSweepMoveDistance || vecDot(slide, st.originalMove) <= 0 {
		return false
	}

	st.remain = slide

	return true
}

func (s *Space) finishUnobstructedSweep(
	st *sweepState,
	remDist, reducedRadius, skinWidth float64,
	filter *QueryFilter,
) {
	proposed := vecAdd(st.cur, st.remain)
	if !isFiniteVec(proposed) {
		return
	}

	if st.hitAny && remDist < skinWidth &&
		s.shallowSeamBlocked(proposed, st.remain, st.originalMove, reducedRadius, skinWidth, filter) {
		return
	}

	st.cur = proposed
}

func normalizeQueryFilter(f QueryFilter) QueryFilter {
	if f.CategoryBits == 0 {
		f.CategoryBits = ^uint64(0)
	}

	if f.MaskBits == 0 {
		f.MaskBits = ^uint64(0)
	}

	return f
}

func (s *Space) castSweep(start, end Vec2, reducedRadius float64, filter *QueryFilter) (bool, float64, Vec2) {
	if reducedRadius > 0 {
		res := s.CircleSweep(CircleSweepRequest{
			Start:       start,
			End:         end,
			Radius:      reducedRadius,
			MaxFraction: 1.0,
			Filter:      filter,
		})

		return res.Hit, res.Fraction, res.Normal
	}

	res := s.Raycast(RaycastRequest{
		Origin: start,
		End:    end,
		Filter: filter,
	})

	return res.Hit, res.Fraction, res.Normal
}

func (s *Space) shallowSeamBlocked(
	proposed, slide, originalMove Vec2,
	reducedRadius, skinWidth float64,
	filter *QueryFilter,
) bool {
	origLen := vecLen(originalMove)
	if !isFinite(origLen) || origLen < minSweepMoveDistance {
		return false
	}

	origDir := vecScale(originalMove, 1.0/origLen)

	probeEnd := vecAdd(proposed, vecScale(origDir, skinWidth))
	if !isFiniteVec(probeEnd) {
		return false
	}

	hit, _, outNormal := s.castSweep(proposed, probeEnd, reducedRadius, filter)
	if !hit {
		return false
	}

	inward := vecScale(outNormal, -1.0)
	tangent := Vec2{X: inward.Y, Y: -inward.X}

	return vecDot(slide, tangent)*vecDot(originalMove, tangent) <= 0
}

func vecAdd(a, b Vec2) Vec2 { return Vec2{X: a.X + b.X, Y: a.Y + b.Y} }

func vecSub(a, b Vec2) Vec2 { return Vec2{X: a.X - b.X, Y: a.Y - b.Y} }

func vecScale(v Vec2, s float64) Vec2 { return Vec2{X: v.X * s, Y: v.Y * s} }

func vecDot(a, b Vec2) float64 { return a.X*b.X + a.Y*b.Y }

func vecLen(v Vec2) float64 { return math.Hypot(v.X, v.Y) }
