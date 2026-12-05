package combat_test

// Ported from Rampage's shards/gameplay/internal/abilities/systems/damage_processing_test.go.

import (
	"testing"

	"github.com/argus-labs/world-engine/pkg/next/examples/rampage/combat"
)

func TestSplitEffectiveDamage(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name           string
		actualDamage   int
		targetHPBefore int
		wantEffective  int
		wantOverkill   int
	}{
		{name: "surviving target", actualDamage: 16, targetHPBefore: 100, wantEffective: 16},
		{name: "overkill", actualDamage: 23, targetHPBefore: 20, wantEffective: 20, wantOverkill: 3},
		{name: "exact lethal", actualDamage: 20, targetHPBefore: 20, wantEffective: 20},
		{name: "healing", actualDamage: -20, targetHPBefore: 0, wantEffective: -20},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			effective, overkill := combat.SplitEffectiveDamage(test.actualDamage, test.targetHPBefore)
			if effective != test.wantEffective || overkill != test.wantOverkill {
				t.Fatalf(
					"effective/overkill = %d/%d, want %d/%d",
					effective,
					overkill,
					test.wantEffective,
					test.wantOverkill,
				)
			}
		})
	}
}
