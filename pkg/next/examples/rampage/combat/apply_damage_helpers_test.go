package combat_test

// Ported from Rampage's shards/gameplay/internal/abilities/systems/apply_damage_helpers_test.go.

import (
	"testing"

	"github.com/argus-labs/world-engine/pkg/next/examples/rampage/combat"
)

func TestResolveHookRawDamageUsesEffectiveProjectileDamageBudget(t *testing.T) {
	baseDamage, damage, modifierAmount := combat.ResolveHookRawDamage(combat.HookContext{
		UseProjBudget: true,
		ProjBudget:    200,
		DamageMult:    2,
	})
	if baseDamage != 200 {
		t.Fatalf("base damage = %v, want 200", baseDamage)
	}

	if damage != 200 {
		t.Fatalf("damage = %v, want 200", damage)
	}

	if modifierAmount != 0 {
		t.Fatalf("modifier amount = %v, want 0", modifierAmount)
	}
}
