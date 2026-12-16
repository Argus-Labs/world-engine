package box2d_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/pkg/box2d"
)

type manifoldCase struct {
	name   string
	points int
	result box2d.Manifold
}

//nolint:maintidx // straight-line table of collision configurations.
func computeManifolds() []manifoldCase {
	var cases []manifoldCase

	add := func(name string, points int, m box2d.Manifold) {
		cases = append(cases, manifoldCase{name, points, m})
	}

	circleSmall := box2d.Circle{Center: box2d.Vec2{X: 0.1, Y: -0.05}, Radius: 0.25}
	circleBig := box2d.Circle{Center: box2d.Vec2{}, Radius: 0.5}
	capsuleH := box2d.Capsule{Center1: box2d.Vec2{X: -0.5, Y: 0}, Center2: box2d.Vec2{X: 0.5, Y: 0}, Radius: 0.2}
	capsuleV := box2d.Capsule{Center1: box2d.Vec2{X: 0, Y: -0.4}, Center2: box2d.Vec2{X: 0, Y: 0.4}, Radius: 0.15}
	box := box2d.MakeBox(0.5, 0.5)
	boxWide := box2d.MakeBox(1.0, 0.25)
	roundedBox := box2d.MakeBox(0.4, 0.4)
	roundedBox.Radius = 0.1
	square := box2d.MakeSquare(0.35)
	segment := box2d.Segment{Point1: box2d.Vec2{X: -1, Y: 0}, Point2: box2d.Vec2{X: 1, Y: 0}}
	segmentDiag := box2d.Segment{Point1: box2d.Vec2{X: -1, Y: -0.5}, Point2: box2d.Vec2{X: 1, Y: 0.5}}
	chainFlat := box2d.ChainSegment{
		Ghost1:  box2d.Vec2{X: -2, Y: 0},
		Segment: box2d.Segment{Point1: box2d.Vec2{X: -1, Y: 0}, Point2: box2d.Vec2{X: 1, Y: 0}},
		Ghost2:  box2d.Vec2{X: 2, Y: 0},
	}
	chainConvex := box2d.ChainSegment{
		Ghost1:  box2d.Vec2{X: -2, Y: 1},
		Segment: box2d.Segment{Point1: box2d.Vec2{X: -1, Y: 0}, Point2: box2d.Vec2{X: 1, Y: 0}},
		Ghost2:  box2d.Vec2{X: 2, Y: 1},
	}
	chainConcave := box2d.ChainSegment{
		Ghost1:  box2d.Vec2{X: -2, Y: -1},
		Segment: box2d.Segment{Point1: box2d.Vec2{X: -1, Y: 0}, Point2: box2d.Vec2{X: 1, Y: 0}},
		Ghost2:  box2d.Vec2{X: 2, Y: -1},
	}

	// b2CollideCircles
	add("circles_overlap", 1, box2d.CollideCircles(&circleBig, xf(0, 0, 0), &circleSmall, xf(0.6, 0.1, 0.3)))
	add("circles_touch", 1, box2d.CollideCircles(&circleBig, xf(-0.2, 0.4, 1.1), &circleBig, xf(0.75, 0.3, -0.4)))
	add("circles_speculative", 1, box2d.CollideCircles(&circleBig, xf(0, 0, 0), &circleBig, xf(1.01, 0, 0)))
	add("circles_separated", 0, box2d.CollideCircles(&circleBig, xf(0, 0, 0), &circleBig, xf(2.5, 0, 0)))

	// b2CollideCapsuleAndCircle
	add("capsule_circle_interior", 1, box2d.CollideCapsuleAndCircle(&capsuleH, xf(0, 0, 0.2), &circleSmall, xf(0.1, 0.5, 0)))
	add("capsule_circle_end", 1, box2d.CollideCapsuleAndCircle(&capsuleH, xf(0, 0, 0), &circleSmall, xf(0.75, 0.25, 0.5)))
	add("capsule_circle_separated", 0, box2d.CollideCapsuleAndCircle(&capsuleH, xf(0, 0, 0), &circleSmall, xf(0, 3, 0)))

	// b2CollidePolygonAndCircle
	add("polygon_circle_face", 1, box2d.CollidePolygonAndCircle(&box, xf(0, 0, 0), &circleSmall, xf(0, 0.75, 0.1)))
	add("polygon_circle_vertex", 1, box2d.CollidePolygonAndCircle(&box, xf(0, 0, 0), &circleSmall, xf(0.62, 0.66, 0)))
	add("polygon_circle_inside", 1, box2d.CollidePolygonAndCircle(&box, xf(0, 0, 0), &circleSmall, xf(0, 0.1, 0)))
	add("polygon_circle_rounded", 1, box2d.CollidePolygonAndCircle(&roundedBox, xf(0.2, -0.1, 0.7), &circleBig, xf(0.3, 0.9, 0)))
	add("polygon_circle_separated", 0, box2d.CollidePolygonAndCircle(&box, xf(0, 0, 0), &circleSmall, xf(0, 2, 0)))

	// b2CollideCapsules
	add("capsules_parallel", 2, box2d.CollideCapsules(&capsuleH, xf(0, 0, 0), &capsuleH, xf(0.1, 0.35, 0)))
	add("capsules_parallel_rot", 2, box2d.CollideCapsules(&capsuleH, xf(0.3, -0.2, 0.25), &capsuleH, xf(0.35, 0.2, 0.25)))
	add("capsules_cross", 1, box2d.CollideCapsules(&capsuleH, xf(0, 0, 0), &capsuleV, xf(0.2, 0.7, 0)))
	add("capsules_end_end", 1, box2d.CollideCapsules(&capsuleH, xf(0, 0, 0), &capsuleH, xf(1.3, 0.05, 0)))
	add("capsules_oblique", 2, box2d.CollideCapsules(&capsuleH, xf(0, 0, 0), &capsuleH, xf(0.4, 0.3, 0.6)))
	add("capsules_speculative", 2, box2d.CollideCapsules(&capsuleH, xf(0, 0, 0), &capsuleH, xf(0, 0.41, 0)))
	add("capsules_separated", 0, box2d.CollideCapsules(&capsuleH, xf(0, 0, 0), &capsuleH, xf(0, 1.5, 0)))

	// b2CollideSegmentAndCapsule
	add("segment_capsule_parallel", 2, box2d.CollideSegmentAndCapsule(&segment, xf(0, 0, 0), &capsuleH, xf(0, 0.15, 0)))
	add("segment_capsule_diag", 2, box2d.CollideSegmentAndCapsule(&segmentDiag, xf(0, 0, 0), &capsuleH, xf(0, 0.25, 0.2)))
	add("segment_capsule_separated", 0, box2d.CollideSegmentAndCapsule(&segment, xf(0, 0, 0), &capsuleH, xf(0, 2, 0)))

	// b2CollidePolygonAndCapsule
	add("polygon_capsule_face", 2, box2d.CollidePolygonAndCapsule(&box, xf(0, 0, 0), &capsuleH, xf(0, 0.65, 0)))
	add("polygon_capsule_rot", 2, box2d.CollidePolygonAndCapsule(&boxWide, xf(0, 0, -0.1), &capsuleV, xf(0.5, 0.7, 0.3)))

	// b2CollidePolygons
	add("polygons_face_overlap", 2, box2d.CollidePolygons(&box, xf(0, 0, 0), &box, xf(0, 0.98, 0)))
	add("polygons_face_slide", 2, box2d.CollidePolygons(&box, xf(0, 0, 0), &box, xf(0.35, 0.98, 0)))
	add("polygons_rotated", 2, box2d.CollidePolygons(&box, xf(0, 0, 0.1), &square, xf(0.2, 0.8, -0.35)))
	add("polygons_rounded", 2, box2d.CollidePolygons(&roundedBox, xf(0, 0, 0), &roundedBox, xf(0.1, 0.95, 0.05)))
	add("polygons_vertex_vertex", 1, box2d.CollidePolygons(&box, xf(0, 0, 0), &box, xf(1.005, 1.005, 0)))
	add("polygons_speculative", 2, box2d.CollidePolygons(&box, xf(0, 0, 0), &box, xf(0, 1.01, 0)))
	add("polygons_wide_narrow", 2, box2d.CollidePolygons(&boxWide, xf(0, 0, 0), &box, xf(0.75, 0.7, 0.4)))
	add("polygons_separated", 0, box2d.CollidePolygons(&box, xf(0, 0, 0), &box, xf(0, 1.5, 0)))

	// b2CollideSegmentAndCircle
	add("segment_circle_interior", 1, box2d.CollideSegmentAndCircle(&segment, xf(0, 0, 0), &circleSmall, xf(0, 0.25, 0)))
	add("segment_circle_end", 1, box2d.CollideSegmentAndCircle(&segment, xf(0, 0, 0.15), &circleBig, xf(1.2, 0.4, 0)))
	add("segment_circle_separated", 0, box2d.CollideSegmentAndCircle(&segment, xf(0, 0, 0), &circleSmall, xf(0, 2, 0)))

	// b2CollideSegmentAndPolygon
	add("segment_polygon_face", 2, box2d.CollideSegmentAndPolygon(&segment, xf(0, 0, 0), &box, xf(0, 0.45, 0)))
	add("segment_polygon_diag", 2, box2d.CollideSegmentAndPolygon(&segmentDiag, xf(0, 0, 0), &square, xf(0.3, 0.4, 0.2)))
	add("segment_polygon_separated", 0, box2d.CollideSegmentAndPolygon(&segment, xf(0, 0, 0), &box, xf(0, 2, 0)))

	// b2CollideChainSegmentAndCircle
	add("chain_circle_interior", 1, box2d.CollideChainSegmentAndCircle(&chainFlat, xf(0, 0, 0), &circleSmall, xf(0, -0.2, 0)))
	add("chain_circle_wrong_side", 0, box2d.CollideChainSegmentAndCircle(&chainFlat, xf(0, 0, 0), &circleSmall, xf(0, 0.4, 0)))
	add("chain_circle_ghost_reject", 0, box2d.CollideChainSegmentAndCircle(&chainFlat, xf(0, 0, 0), &circleBig, xf(-1.1, -0.3, 0)))
	add("chain_circle_convex_admit", 1, box2d.CollideChainSegmentAndCircle(&chainConvex, xf(0, 0, 0), &circleBig, xf(-1.1, -0.3, 0)))

	// b2CollideChainSegmentAndCapsule (fresh cache per call, as the narrow
	// phase does on a cold contact).
	chainCapsule := func(seg *box2d.ChainSegment, xfA box2d.Transform, capsule *box2d.Capsule, xfB box2d.Transform) box2d.Manifold {
		var cache box2d.SimplexCache
		return box2d.CollideChainSegmentAndCapsule(seg, xfA, capsule, xfB, &cache)
	}
	add("chain_capsule_parallel", 2, chainCapsule(&chainFlat, xf(0, 0, 0), &capsuleH, xf(0, -0.15, 0)))
	add("chain_capsule_oblique", 2, chainCapsule(&chainFlat, xf(0, 0, 0), &capsuleH, xf(0.4, -0.3, 0.5)))
	add("chain_capsule_concave", 2, chainCapsule(&chainConcave, xf(0, 0, 0), &capsuleH, xf(-0.8, -0.2, 0)))
	add("chain_capsule_separated", 0, chainCapsule(&chainFlat, xf(0, 0, 0), &capsuleH, xf(0, -2, 0)))

	// b2CollideChainSegmentAndPolygon
	chainPolygon := func(seg *box2d.ChainSegment, xfA box2d.Transform, poly *box2d.Polygon, xfB box2d.Transform) box2d.Manifold {
		var cache box2d.SimplexCache
		return box2d.CollideChainSegmentAndPolygon(seg, xfA, poly, xfB, &cache)
	}
	add("chain_polygon_face", 2, chainPolygon(&chainFlat, xf(0, 0, 0), &box, xf(0, -0.4, 0)))
	add("chain_polygon_rot", 2, chainPolygon(&chainFlat, xf(0, 0, 0), &square, xf(0.3, -0.35, 0.3)))
	add("chain_polygon_speculative", 2, chainPolygon(&chainFlat, xf(0, 0, 0), &box, xf(0, -0.51, 0)))
	add("chain_polygon_convex_end", 2, chainPolygon(&chainConvex, xf(0, 0, 0), &square, xf(1.1, -0.3, 0.2)))
	add("chain_polygon_concave", 2, chainPolygon(&chainConcave, xf(0, 0, 0), &box, xf(-0.6, -0.45, 0)))
	add("chain_polygon_wrong_side", 0, chainPolygon(&chainFlat, xf(0, 0, 0), &box, xf(0, 0.6, 0)))

	return cases
}

// Compare the whole manifold, including inactive fields. Check bits of
// the contact geometry as well so a change in the sign of zero is visible.
func TestManifoldDeterminism(t *testing.T) {
	t.Parallel()

	first, second := computeManifolds(), computeManifolds()
	require.Len(t, second, len(first))

	for i, tc := range first {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			want, got := tc.result, second[i].result
			require.Equal(t, tc.points, got.PointCount)
			require.Equal(t, want, got)
			requireVecBitsEqual(t, want.Normal, got.Normal)

			for j := range want.PointCount {
				p, q := want.Points[j], got.Points[j]
				requireVecBitsEqual(t, p.ClipPoint, q.ClipPoint)
				requireVecBitsEqual(t, p.AnchorA, q.AnchorA)
				requireVecBitsEqual(t, p.AnchorB, q.AnchorB)
				requireBitEqual(t, p.Separation, q.Separation)
			}
		})
	}
}
