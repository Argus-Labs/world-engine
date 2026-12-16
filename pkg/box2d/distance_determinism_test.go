package box2d_test

import (
	"math"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/pkg/box2d"
)

// The fixed seed and LCG reproduce the same 50 pairs of proxies and sweeps.
type distanceRNG struct {
	state uint64
}

func (r *distanceRNG) next() uint64 {
	r.state = r.state*6364136223846793005 + 1442695040888963407
	return r.state
}

func distanceProxy(r *distanceRNG) box2d.ShapeProxy {
	kind := srcIntn(r, 4)

	radius := 0.0
	if srcIntn(r, 2) == 1 {
		radius = srcRange(r, 0.05, 0.3)
	}

	switch kind {
	case 0:
		// Circle: single point with a guaranteed radius.
		center := box2d.Vec2{X: srcRange(r, -1, 1), Y: srcRange(r, -1, 1)}
		return box2d.MakeProxy([]box2d.Vec2{center}, 1, srcRange(r, 0.05, 0.5))
	case 1:
		// Segment or capsule.
		points := []box2d.Vec2{
			{X: srcRange(r, -1, 1), Y: srcRange(r, -1, 1)},
			{X: srcRange(r, -1, 1), Y: srcRange(r, -1, 1)},
		}

		return box2d.MakeProxy(points, 2, radius)
	case 2:
		// Triangle.
		s := srcRange(r, 0.2, 1.0)
		points := []box2d.Vec2{{X: -s, Y: 0}, {X: s, Y: 0}, {X: 0, Y: s}}

		return box2d.MakeProxy(points, 3, radius)
	default:
		// Box.
		hw := srcRange(r, 0.2, 1.0)
		hh := srcRange(r, 0.2, 1.0)
		points := []box2d.Vec2{
			{X: -hw, Y: -hh}, {X: hw, Y: -hh}, {X: hw, Y: hh}, {X: -hw, Y: hh},
		}

		return box2d.MakeProxy(points, 4, radius)
	}
}

func distanceTransform(r *distanceRNG) box2d.Transform {
	return box2d.Transform{
		P: box2d.Vec2{X: srcRange(r, -2, 2), Y: srcRange(r, -2, 2)},
		Q: box2d.MakeRot(srcRange(r, -box2d.Pi, box2d.Pi)),
	}
}

func distanceSweep(r *distanceRNG) box2d.Sweep {
	return box2d.Sweep{
		LocalCenter: box2d.Vec2{X: srcRange(r, -0.2, 0.2), Y: srcRange(r, -0.2, 0.2)},
		C1:          box2d.Vec2{X: srcRange(r, -2, 2), Y: srcRange(r, -2, 2)},
		C2:          box2d.Vec2{X: srcRange(r, -2, 2), Y: srcRange(r, -2, 2)},
		Q1:          box2d.MakeRot(srcRange(r, -box2d.Pi, box2d.Pi)),
		Q2:          box2d.MakeRot(srcRange(r, -box2d.Pi, box2d.Pi)),
	}
}

func TestDistanceDeterminism(t *testing.T) {
	t.Parallel()

	rng := &distanceRNG{state: 0x9E3779B97F4A7C15}
	for i := range 50 {
		proxyA := distanceProxy(rng)
		proxyB := distanceProxy(rng)

		distanceInput := box2d.DistanceInput{
			ProxyA:     proxyA,
			ProxyB:     proxyB,
			TransformA: distanceTransform(rng),
			TransformB: distanceTransform(rng),
			UseRadii:   i%2 == 0,
		}

		// Start both queries with a cold cache.
		first := box2d.ShapeDistance(&distanceInput, &box2d.SimplexCache{}, nil)
		second := box2d.ShapeDistance(&distanceInput, &box2d.SimplexCache{}, nil)
		require.Equal(t, first, second, "shape distance for pair %d", i)
		requireBitEqual(t, first.Distance, second.Distance)
		requireVecBitsEqual(t, first.PointA, second.PointA)
		requireVecBitsEqual(t, first.PointB, second.PointB)
		requireVecBitsEqual(t, first.Normal, second.Normal)

		if first.Distance > 0 {
			span := math.Hypot(first.PointB.X-first.PointA.X, first.PointB.Y-first.PointA.Y)
			require.InDelta(t, span, first.Distance, 1e-12, "closest points for pair %d", i)
		}

		toiInput := box2d.TOIInput{
			ProxyA:      proxyA,
			ProxyB:      proxyB,
			SweepA:      distanceSweep(rng),
			SweepB:      distanceSweep(rng),
			MaxFraction: 1.0,
		}
		hit := box2d.TimeOfImpact(&toiInput)
		replay := box2d.TimeOfImpact(&toiInput)

		require.NotEqual(t, box2d.TOIStateUnknown, hit.State)
		require.GreaterOrEqual(t, hit.Fraction, 0.0)
		require.LessOrEqual(t, hit.Fraction, toiInput.MaxFraction)
		require.Equal(t, hit.State, replay.State, "time of impact for pair %d", i)
		requireBitEqual(t, hit.Fraction, replay.Fraction)
		requireVecBitsEqual(t, hit.Point, replay.Point)
		requireVecBitsEqual(t, hit.Normal, replay.Normal)
	}
}
