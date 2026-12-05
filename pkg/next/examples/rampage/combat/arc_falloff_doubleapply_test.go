package combat_test

// Ported from Rampage's shards/gameplay/internal/abilities/systems/arc_falloff_doubleapply_test.go.
//
// The tests pin a contract between the arc follow-up code and the damage resolver: the resolver's
// budget branch applies a hit's on-hit effect and AoE falloff multipliers once per hop, so the
// budget an arc seeds must carry neither. The arc half (arc_hook_behavior.go) is not in the port.
// The resolver's half is, and it is what the port asserts: the seed is the resolver's answer on
// the context the arc code hands it, the replay is the context the arc code builds for the chained
// target, and both are written out here the way that code builds them. What the arc code itself
// decides (that a hook flagged arc is found, that the replay keeps the multipliers and takes the
// budget branch) has no port to be asserted on.

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/pkg/next/examples/rampage/combat"
)

// arcFollowupContexts returns the two contexts the arc follow-up path resolves for an arc-flagged
// applyDamage hook of 10 base damage, raised by a hit that carries the given AoE falloff and on-hit
// effect multipliers: the one it seeds the per-hop budget from, and, given that budget, the one it
// replays on the chained target.
//
//   - Seed (resolveArcFollowupConfig, arc_hook_behavior.go:144-148): a copy of the hit's context
//     with the hook bound and both per-hop multipliers cleared.
//   - Replay (emitHookPayloadForArcTarget, arc_hook_behavior.go:378-399): the hit's context aimed at
//     the next target, the arc hook routed through the budget branch with the seed as its budget.
//     The hit's multipliers stay on it.
//
// The hook's arc, distance and bounce parameters are read by the arc code only.
func arcFollowupContexts(falloff, effect float32) (combat.HookContext, func(budget float32) combat.HookContext) {
	const baseDamage float32 = 10

	arcHook := combat.HookSpec{Kind: combat.HookApplyDamage, Damage: baseDamage}
	baseCtx := combat.HookContext{Caster: 7, Target: 99, AoEFalloff: falloff, OnHitEffectMult: effect}

	seedCtx := baseCtx
	seedCtx.Spec = arcHook
	seedCtx.OnHitEffectMult = 0
	seedCtx.AoEFalloff = 0

	replay := func(budget float32) combat.HookContext {
		replayCtx := baseCtx
		replayCtx.Target = 123
		replayCtx.Spec = arcHook
		replayCtx.EntityType = combat.EntityTypeEnemy
		replayCtx.UseProjBudget = true
		replayCtx.ProjBudget = budget
		replayCtx.ContextDamage = float64(budget)

		return replayCtx
	}

	return seedCtx, replay
}

// resolveArcFollowupDamage replays the seed->emit->resolve path the AoE on-hit path drives for an
// arc-flagged applyDamage and reports the seed budget and the damage dealt on the chained target.
// The caster is not a known owner, so the resolver skips power and buff scaling: the seed budget is
// the hook's authored base damage.
func resolveArcFollowupDamage(falloff, effect float32) (float32, float32) {
	seedCtx, replay := arcFollowupContexts(falloff, effect)

	_, seedBudget, _ := combat.ResolveHookRawDamage(seedCtx)
	_, dealt, _ := combat.ResolveHookRawDamage(replay(seedBudget))

	return seedBudget, dealt
}

// TestArcFollowupSeedExcludesFalloff is the core regression: on a non-core AoE hit the arc seed
// must NOT pre-bake AoEFalloffMultiplier. The budget branch applies falloff exactly once per
// hop, so a base-10 hook at falloff 0.25 deals 2.5 (= 10*0.25), not 0.625 (= 10*0.25*0.25).
func TestArcFollowupSeedExcludesFalloff(t *testing.T) {
	t.Parallel()

	seedBudget, dealt := resolveArcFollowupDamage(0.25, 0)

	// The seed budget is the raw, pre-falloff base damage — symmetric with the projectile
	// seed, which excludes effect/falloff for the budget branch to apply once per hop.
	require.InDelta(t, 10.0, float64(seedBudget), 1e-6,
		"seed budget must exclude falloff; the budget branch applies it once per hop")

	// Dealt damage = base*falloff = 2.5, NOT base*falloff*falloff = 0.625.
	require.InDelta(t, 2.5, float64(dealt), 1e-6,
		"dealt damage must apply falloff exactly once (10*0.25=2.5), not twice (0.625)")

	// Why the seed must exclude it: the budget branch attenuates whatever budget it is given. A
	// budget that had the falloff baked in, as before the fix, comes out attenuated twice.
	_, replay := arcFollowupContexts(0.25, 0)
	_, twice, _ := combat.ResolveHookRawDamage(replay(2.5))
	require.InDelta(t, 0.625, float64(twice), 1e-6, "the budget branch applies the falloff to any budget")
}

// TestArcFollowupSeedExcludesOnHitEffect pins the symmetric defect on the effect axis. The
// budget branch re-applies OnHitEffectMultiplier, so the seed must NOT pre-bake it either.
func TestArcFollowupSeedExcludesOnHitEffect(t *testing.T) {
	t.Parallel()

	seedBudget, dealt := resolveArcFollowupDamage(1.0, 2.0)

	require.InDelta(t, 10.0, float64(seedBudget), 1e-6,
		"seed budget must exclude OnHitEffectMultiplier; the budget branch applies it once")
	// Dealt = base * effect * falloff = 10 * 2 * 1 = 20, NOT base * effect * effect * falloff = 40.
	require.InDelta(t, 20.0, float64(dealt), 1e-6,
		"dealt damage must apply OnHitEffectMultiplier exactly once (10*2=20), not twice (40)")

	// A budget that had the effect baked in comes out amplified twice.
	_, replay := arcFollowupContexts(1.0, 2.0)
	_, twice, _ := combat.ResolveHookRawDamage(replay(20))
	require.InDelta(t, 40.0, float64(twice), 1e-6, "the budget branch applies the effect to any budget")
}
