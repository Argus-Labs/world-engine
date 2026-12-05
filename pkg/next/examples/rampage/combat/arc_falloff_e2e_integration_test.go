package combat_test

// Ported from Rampage's
// shards/gameplay/internal/abilities/systems/arc_falloff_e2e_integration_test.go.
//
// arc_falloff_e2e_integration_test.go is the companion to arc_falloff_doubleapply_test.go that goes
// through a running world. In Rampage it drives EmitArcFollowupPayloads, whose physics query finds
// the chained target, and resolves the replayed hook by hand; it sits behind the integration build
// tag. The arc code and its physics query are not in the port, so here the replayed hook is the
// one arc_falloff_doubleapply_test.go writes out, aimed at the second enemy, and what is real is
// the other end: it goes in at HookExecutorSystem and through ApplyDamageHookSystem and
// DamageProcessingSystem in a tick, with no build tag.

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/pkg/next/cardinal/cardinaltest"
	"github.com/argus-labs/world-engine/pkg/next/examples/rampage/combat"
)

const (
	arcE2EFalloff float32 = 0.25 // non-core AoE rim hit: a value < 1 surfaces the double-apply.
	arcE2EEnemyAX float64 = 2    // original AoE impact target.
	arcE2EEnemyBX         = 4    // first arc-chain hop target.
)

// TestArcFollowupE2E_FalloffAppliedOnceThroughSpatialPipeline is the end-to-end regression. A
// base-10 hook on a 0.25-falloff non-core AoE hit must deal 2.5 (= 10*0.25) on the chained
// target, from the pre-falloff seed budget (= 10). Pre-fix the seed baked falloff in (budget 2.5)
// and the budget branch re-applied it (dealt 0.625).
func TestArcFollowupE2E_FalloffAppliedOnceThroughSpatialPipeline(t *testing.T) {
	w := newCombatWorld(t, combat.Config{})
	enemyA := spawnEnemy(w, "arc_target", 100, combat.Position{X: arcE2EEnemyAX})
	enemyB := spawnEnemy(w, "arc_target", 100, combat.Position{X: arcE2EEnemyBX})

	// The caster is a stand-in that is not alive, so no stats or buffs scale the hit: the seed
	// budget is the authored base damage and the only per-hop term is falloff.
	caster := spawnPlayer(w, w.Player("gone"), "Gone", 100)
	w.Destroy(caster)

	seedCtx, replay := arcFollowupContexts(arcE2EFalloff, 0)
	seedCtx.Caster, seedCtx.Target, seedCtx.AbilityID = caster, enemyA, "test_arc_e2e"

	// The budget the hop reports is the pre-falloff seed budget (= base).
	_, seedBudget, _ := combat.ResolveHookRawDamage(seedCtx)
	require.InDelta(t, 10.0, float64(seedBudget), 1e-6,
		"hop DamageBudget must be the pre-falloff seed budget (10), not the seed-baked 2.5")

	// The replay on the chained target, enemy B.
	replayCtx := replay(seedBudget)
	replayCtx.Caster, replayCtx.Target, replayCtx.AbilityID = caster, enemyB, "test_arc_e2e"
	replayCtx.TargetPos = combat.TargetPoint{X: arcE2EEnemyBX}
	replayCtx.SourceKind = combat.SourceKindAoE

	sendHook(w, replayCtx)
	w.Tick()

	// The hop's dealt damage = base*falloff = 2.5, applied exactly once. Pre-fix this was 0.625.
	hits := cardinaltest.Signals[combat.ApplyDamageSignal](w)
	require.Len(t, hits, 1, "the replayed hook is one hit")
	require.Equal(t, enemyB, hits[0].Target, "the hit lands on the chained target")
	require.InDelta(t, 2.5, float64(hits[0].Damage), 1e-6,
		"dealt damage on the chained target must be base*falloff (10*0.25=2.5), not base*falloff*falloff (0.625)")

	// And in HP: 2.5 rounds up to 3, where a doubly attenuated 0.625 would cost 1.
	require.Equal(t, 97, mustGet[combat.Health](t, w, enemyB).HP)
	require.Equal(t, 100, mustGet[combat.Health](t, w, enemyA).HP, "the replay is aimed at the chained target only")
}
