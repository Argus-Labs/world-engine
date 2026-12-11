// Ported to Go from Box2D v3.2.0 (https://github.com/erincatto/box2d) — file src/core.c, include/box2d/constants.h.

package box2d_test

import (
	"math"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/pkg/box2d"
)

// requireSameBits compares two float64 values by bit pattern, which is stricter
// than == (it separates -0 from 0 and rejects any last-bit drift).
func requireSameBits(t *testing.T, name string, want, got float64) {
	t.Helper()

	require.Equal(t, math.Float64bits(want), math.Float64bits(got),
		"%s: want %v (bits %#016x), got %v (bits %#016x)",
		name, want, math.Float64bits(want), got, math.Float64bits(got))
}

// TestLengthScaledDefaultsAreBitIdentical pins the default tolerances to the
// exact values the package used when they were untyped constants. The wanted
// values below are written as untyped constant expressions, so the compiler
// folds them the same way it folded the originals.
func TestLengthScaledDefaultsAreBitIdentical(t *testing.T) {
	t.Parallel()

	requireSameBits(t, "GetLengthUnitsPerMeter", 1.0, box2d.GetLengthUnitsPerMeter())
	requireSameBits(t, "LinearSlop", 0.005, box2d.LinearSlop)
	requireSameBits(t, "Huge", 100000.0, box2d.Huge)
	requireSameBits(t, "SpeculativeDistance", 4.0*0.005, box2d.SpeculativeDistance)
	requireSameBits(t, "ContactRecycleDistance", 10.0*0.005, box2d.ContactRecycleDistance)
	requireSameBits(t, "MaxAABBMargin", 0.05, box2d.MaxAABBMargin)
}

// TestLengthScaledDerivedExpressionsAreBitIdentical covers the expressions the
// collision code builds from LinearSlop. Those used to be folded at compile
// time and are now evaluated at run time, which is a separate rounding path, so
// each one is pinned against the constant expression it replaced.
func TestLengthScaledDerivedExpressionsAreBitIdentical(t *testing.T) {
	t.Parallel()

	slop := box2d.LinearSlop

	// manifold.go: slopBias and slopTenth.
	requireSameBits(t, "0.1*LinearSlop", 0.1*0.005, 0.1*slop)
	// hull.go: collinearity and welding tolerances.
	requireSameBits(t, "2.0*LinearSlop", 2.0*0.005, 2.0*slop)
	requireSameBits(t, "16.0*LinearSlop*LinearSlop", 16.0*0.005*0.005, 16.0*slop*slop)
}
