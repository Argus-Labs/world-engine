package combat_test

// Ported from Rampage's shards/gameplay/internal/abilities/systems/aoe_target_type_mob_test.go.
//
// Of TestMobTargetTypeAndHookParams only the entity-type list of the onlyEntityType gate is in the
// port: the "mob" target type is the AoE collision's, the parameter reads are the loader's and the
// status VFX table is status_effects.go's. The list is asserted as Rampage asserts it and then once
// more through HookExecutorSystem, which is where the port reads it. A buff's source is an entity
// here, not a string.

import (
	"math"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/pkg/next/cardinal"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/cardinaltest"
	"github.com/argus-labs/world-engine/pkg/next/examples/rampage/combat"
)

// Warden ground slam: a "mob" AoE buffs the caster's fellow mobs, and onlyEntityType splits the
// shared OnAoEEnter hooks between the player-damage AoE and the mob-buff AoE.
func TestMobTargetTypeAndHookParams(t *testing.T) {
	if !combat.EntityTypeListed("player,construct", combat.EntityTypeConstruct) ||
		combat.EntityTypeListed("player,construct", combat.EntityTypeEnemy) ||
		combat.EntityTypeListed("player", "") {
		t.Error("EntityTypeListed mismatch")
	}

	// The same three cases at the gate that reads the list: a hook that names entity types reaches
	// its handler only for a hit on one of them.
	for _, tc := range []struct {
		only, entityType string
		want             bool
	}{
		{"player,construct", combat.EntityTypeConstruct, true},
		{"player,construct", combat.EntityTypeEnemy, false},
		{"player", "", false},
	} {
		w := newCombatWorld(t, combat.Config{})
		target := spawnEnemy(w, "warden", 100, combat.Position{})

		sendHook(w, combat.HookContext{
			Target:     target,
			EntityType: tc.entityType,
			Spec: combat.HookSpec{
				Kind:           combat.HookApplyBuff,
				OnlyEntityType: tc.only,
				BuffType:       combat.BuffTypeStackingDamage,
				ModifierAmount: 0.25,
				DurationSec:    -1,
			},
		})
		w.Tick()

		dispatched := cardinaltest.Signals[combat.DispatchedHookSignal](w)
		require.Equal(t, tc.want, len(dispatched) == 1, "onlyEntityType %q, hit on %q", tc.only, tc.entityType)
		require.Equal(t, tc.want, len(buffsOn(w, target)) == 1,
			"onlyEntityType %q, hit on %q: the buff lands only past the gate", tc.only, tc.entityType)
	}
}

// Two wardens' slams stack on one mob (+25% each), unlike plain "damage" buffs where the strongest wins.
func TestStackingDamageBuffsAddUpAcrossSources(t *testing.T) {
	stacking := func(source cardinal.Entity) combat.Buff {
		return combat.Buff{BuffType: combat.BuffTypeStackingDamage, ModifierAmount: 0.25, Source: source}
	}

	cases := []struct {
		name  string
		buffs []combat.Buff
		want  float64
	}{
		{"one warden", []combat.Buff{stacking(1)}, 1.25},
		{"two wardens", []combat.Buff{stacking(1), stacking(2)}, 1.5},
		{"plain damage keeps strongest", []combat.Buff{
			{BuffType: combat.BuffTypeDamage, ModifierAmount: 0.25},
			{BuffType: combat.BuffTypeDamage, ModifierAmount: 0.1},
		}, 1.25},
		{"capped at 2x", []combat.Buff{stacking(1), stacking(2), stacking(3), stacking(4), stacking(5)}, 2},
	}
	for _, c := range cases {
		if got := combat.SumBuffs(slices.Values(c.buffs)).AttackDamageMultiplier(); math.Abs(got-c.want) > 1e-6 {
			t.Errorf("%s: multiplier = %v, want %v", c.name, got, c.want)
		}
	}
}
