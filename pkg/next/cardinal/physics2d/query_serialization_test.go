package physics2d_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	physics "github.com/argus-labs/world-engine/pkg/next/cardinal/physics2d"
)

// TestQuery_EmptyOverlapIsEmptyNonNilSlice pins the shape of a miss: OverlapAABB returns an empty
// slice that is not nil, whatever the reason nothing overlaps, so that a caller that encodes the
// result writes an empty list and not a null.
func TestQuery_EmptyOverlapIsEmptyNonNilSlice(t *testing.T) {
	t.Parallel()

	h := newWorld(t, withZeroGravity())
	far := h.spawn("far", 500, 500, body(physics.BodyTypeStatic, withFilter(box(1, 1), 0xFFFF, 0xFFFF, 0)))
	h.tickN(2)

	requireMiss := func(hits []physics.OverlapHit, why string) {
		t.Helper()
		require.Empty(t, hits, "%s: there should be no hits", why)
		require.NotNil(t, hits, "%s: an empty hit list must stay non-nil", why)
	}

	requireMiss(h.overlapAABB(-1, -1, 1, 1, nil), "an empty region")
	requireMiss(h.overlapAABB(499, 499, 499, 501, nil), "a box of no area over a body")
	requireMiss(h.overlapAABB(499, 499, 501, 501, &physics.QueryFilter{}), "a filter no shape passes")

	// The body is there: the same region with a filter that lets it through finds it.
	require.Equal(t, []physics.OverlapHit{{Entity: far, Shape: 0}}, h.overlapAABB(499, 499, 501, 501, nil))

	// A query that has to build the world first answers the same way.
	h.invalidate()
	requireMiss(h.overlapAABB(-1, -1, 1, 1, nil), "an empty region of a world the query built")

	// So does a query of a world with nothing in it.
	require.True(t, h.destroy(far))
	h.tick()
	requireMiss(h.overlapAABB(499, 499, 501, 501, nil), "a world with no bodies")
}
