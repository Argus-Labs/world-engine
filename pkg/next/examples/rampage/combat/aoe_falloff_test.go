package combat_test

// Ported from Rampage's shards/gameplay/internal/abilities/systems/aoe_falloff_test.go.
//
// The falloff multiplier itself, its parameters and the lookup of a zone's shape are the AoE
// collision's (aoe_falloff.go, aoe_collision.go), which the port does not have. What the port has
// is what a hit does with the multiplier it carries, and that is the one test here. Rampage hands
// each hook straight to its handler; here the three go in at the executor and reach their handlers
// in the same tick.

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/pkg/next/cardinal/cardinaltest"
	"github.com/argus-labs/world-engine/pkg/next/examples/rampage/combat"
)

// A hit at the rim of a falloff blast carries a 0.25 multiplier. It scales the hit's direct damage
// and the per-tick damage of a DoT the hit applies, and leaves the strength of a buff the hit
// applies alone: a slow from the rim slows as much as one from the centre.
func TestAoEFalloffScalesDamageAndDoTButNotBuffStrength(t *testing.T) {
	w := newCombatWorld(t, combat.Config{})
	target := spawnEnemy(w, "test_mob", 1000, combat.Position{X: 1, Y: 1})

	// The caster is no live entity, so no stats, buffs or wildcards scale what it deals.
	caster := spawnPlayer(w, w.Player("gone"), "Gone", 100)
	w.Destroy(caster)

	rimHit := func(spec combat.HookSpec) combat.HookContext {
		return combat.HookContext{Caster: caster, Target: target, Spec: spec, AoEFalloff: 0.25}
	}

	sendHook(w, rimHit(combat.HookSpec{Kind: combat.HookApplyDamage, Damage: 100}))
	sendHook(w, rimHit(combat.HookSpec{
		Kind:            combat.HookApplyDot,
		Damage:          40,
		TickIntervalSec: 1,
		DurationSec:     5,
	}))
	sendHook(w, rimHit(combat.HookSpec{
		Kind:           combat.HookApplyBuff,
		BuffType:       combat.BuffTypeMovementSpeed,
		ModifierAmount: -0.4,
		DurationSec:    5,
	}))

	w.Tick()

	hits := cardinaltest.Signals[combat.ApplyDamageSignal](w)
	require.Len(t, hits, 1)
	require.InDelta(t, 25.0, hits[0].Damage, 1e-6, "direct damage is 100 x 0.25")

	dots := dotsOn(w, target)
	require.Len(t, dots, 1)
	require.Equal(t, 10, dots[0].Value.DamagePerTick, "the burn ticks for 40 x 0.25")

	buffs := buffsOn(w, target)
	require.Len(t, buffs, 1)
	require.InDelta(t, -0.4, buffs[0].Value.ModifierAmount, 1e-6, "the slow keeps its authored strength")
}
