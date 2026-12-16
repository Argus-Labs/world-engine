package physics

import (
	"math"
	"time"

	"github.com/argus-labs/world-engine/world"
)

// CircleHistory holds the last 32 ticks of one circular trigger or actor.
// Register it as a private component so each entity generation, checkpoint and
// journal owns its samples. Reset the component on a discontinuity such as
// changing levels. Using this type doesn't require installing the physics module.
type CircleHistory struct {
	Samples [32]CirclePose
}

// CirclePose is a circle in world coordinates as presented on one server tick.
type CirclePose struct {
	Tick   world.TickNum
	Center Vec2
	Radius float64
}

// Record replaces the sample for this tick. A missing or invalid circle
// leaves a gap rather than extending a previous location through the tick.
func (h *CircleHistory) Record(t world.Tick, center Vec2, radius float64) bool {
	index := t.Number % world.TickNum(len(h.Samples))
	if !validCircle(center, radius) || radius == 0 {
		h.Samples[index] = CirclePose{}
		return false
	}

	h.Samples[index] = CirclePose{Tick: t.Number, Center: center, Radius: radius}

	return true
}

// At returns the exact pose a viewer reports seeing if it is within the
// server's rewind allowance. It never rounds up the allowance, clamps a stale
// request into range, interpolates across a gap, or mutates live physics.
func (h *CircleHistory) At(now world.Tick, viewed world.TickNum, allowance time.Duration) (CirclePose, bool) {
	if allowance < 0 || viewed > now.Number {
		return CirclePose{}, false
	}

	age := now.Number - viewed
	//nolint:gosec // allowance is non-negative and Duration is positive.
	if age >= world.TickNum(len(h.Samples)) || age > world.TickNum(allowance/now.Duration()) {
		return CirclePose{}, false
	}

	p := h.Samples[viewed%world.TickNum(len(h.Samples))]
	if p.Tick != viewed || p.Radius <= 0 || !validCircle(p.Center, p.Radius) {
		return CirclePose{}, false
	}

	return p, true
}

// Overlaps tests a circle, including its edge. Pass zero radius for a point.
func (p CirclePose) Overlaps(center Vec2, radius float64) bool {
	if p.Radius <= 0 || !validCircle(p.Center, p.Radius) || !validCircle(center, radius) {
		return false
	}

	dx, dy, r := p.Center.X-center.X, p.Center.Y-center.Y, p.Radius+radius

	return dx*dx+dy*dy <= r*r
}

// IntersectsSweep tests whether a circle moving along a segment touched this pose.
func (p CirclePose) IntersectsSweep(start, end Vec2, radius float64) bool {
	if !validCircle(start, radius) || !validCircle(end, radius) {
		return false
	}

	dx, dy := end.X-start.X, end.Y-start.Y

	length2 := dx*dx + dy*dy
	if length2 == 0 {
		return p.Overlaps(start, radius)
	}

	u := min(1, max(0, ((p.Center.X-start.X)*dx+(p.Center.Y-start.Y)*dy)/length2))

	return p.Overlaps(Vec2{X: start.X + dx*u, Y: start.Y + dy*u}, radius)
}

func validCircle(center Vec2, radius float64) bool {
	return math.Abs(center.X) <= MaxCoordinate && math.Abs(center.Y) <= MaxCoordinate && radius >= 0 &&
		radius <= MaxExtent
}
