package combat_test

// Ported from Rampage's shards/gameplay/internal/abilities/systems/crit_inner_radius_test.go.

import (
	"testing"

	"github.com/argus-labs/world-engine/pkg/next/examples/rampage/combat"
)

// A hit may crit under critInnerRadiusOnly only at full strength: inside the blast's inner radius
// (falloff 1), in a blast with no falloff, or when it did not come from an AoE at all (falloff 0).
func TestIsFullStrengthAoEHit(t *testing.T) {
	for _, tc := range []struct {
		falloff float32
		want    bool
	}{
		{0, true},     // not an AoE hit, or no falloff authored
		{1, true},     // inside the inner radius
		{0.99, false}, // just outside it
		{0.5, false},  // at the rim of a 0.5-falloff blast
	} {
		var ctx combat.HookContext

		ctx.AoEFalloff = tc.falloff
		if got := combat.IsFullStrengthAoEHit(ctx); got != tc.want {
			t.Errorf("falloff %v: full strength = %v, want %v", tc.falloff, got, tc.want)
		}
	}
}
