package combat_test

// Ported from Rampage's shards/gameplay/internal/abilities/systems/activation_gates_test.go.
//
// Rampage reads whether a gated hook ran off the side effect of a reduceCooldown hook, which the
// executor runs itself. The port has no reduceCooldown, and its executor only gates, delays and
// dispatches, so a gate is read off what the executor dispatched: the hook goes in as an
// ExecuteHookSignal, HookExecutorSystem runs alone, and the hook either comes out as a
// DispatchedHookSignal or does not.
//
// The on-crit filter is inline in DamageProcessingSystem here, so the test of it deals a critical
// hit through a whole tick and reads the hooks that hit queued. Rampage's on-crit hooks in that
// test are two spawnAoE and a playSound, kinds the port does not run; the filter does not read the
// kind, so the port's hooks are of kinds it has.
//
// The tests of this file about recording hit counts, creating activations and scaling a blast by
// extra hits drive same_target_scaling.go, activation_hits_lifecycle.go and
// spawn_aoe_hook_system.go, which are not ported.

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/pkg/next/cardinal"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/cardinaltest"
	"github.com/argus-labs/world-engine/pkg/next/examples/rampage/combat"
)

// gatedHit is the part of a hook context the activation and AoE-tag gates read.
type gatedHit struct {
	hitsOnTarget, uniqueTargets int
	aoeTag                      string
}

// runGatedHook runs one hook carrying the given gate parameters through the real
// HookExecutorSystem and reports whether it ran: whether the executor dispatched it to its handler.
func runGatedHook(t *testing.T, hit gatedHit, gate func(*combat.HookSpec)) bool {
	t.Helper()

	spec := combat.HookSpec{Kind: combat.HookApplyStun, DurationSec: 1}
	gate(&spec)

	w := newCombatWorld(t, combat.Config{})
	caster := spawnPlayer(w, w.Player("caster"), "Caster", 100)

	cardinaltest.SendSignal(w, combat.ExecuteHookSignal{
		Context: combat.HookContext{
			Caster:        caster,
			AbilityID:     cooldownTestAbility,
			Spec:          spec,
			HitsOnTarget:  hit.hitsOnTarget,
			UniqueTargets: hit.uniqueTargets,
			AoETag:        hit.aoeTag,
		},
	})
	cardinaltest.RunSystem[combat.HookExecutorSystem](w)

	dispatched := cardinaltest.Signals[combat.DispatchedHookSignal](w)
	if len(dispatched) == 0 {
		return false
	}

	require.Len(t, dispatched, 1, "one hook went in")
	require.Equal(t, spec.Kind, dispatched[0].Kind)
	require.Equal(t, spec, dispatched[0].Context.Spec, "the executor dispatches the hook as it came")

	return true
}

func TestMinUniqueTargetsFiresOncePerNewEnemyPastTheThreshold(t *testing.T) {
	gate := func(s *combat.HookSpec) { s.MinUniqueTargets = 3 }

	for _, test := range []struct {
		name string
		hit  gatedHit
		want bool
	}{
		{"second new enemy", gatedHit{hitsOnTarget: 1, uniqueTargets: 2}, false},
		{"third new enemy", gatedHit{hitsOnTarget: 1, uniqueTargets: 3}, true},
		{"fifth new enemy", gatedHit{hitsOnTarget: 1, uniqueTargets: 5}, true},
		{"repeat hit after the threshold", gatedHit{hitsOnTarget: 2, uniqueTargets: 3}, false},
		{"untracked hit", gatedHit{}, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			require.Equal(t, test.want, runGatedHook(t, test.hit, gate))
		})
	}
}

func TestHitsOnTargetFiresOnlyOnThatHit(t *testing.T) {
	gate := func(s *combat.HookSpec) { s.HitsOnTarget = 4 }
	for hits, want := range map[int]bool{0: false, 1: false, 3: false, 4: true, 5: false} {
		require.Equal(t, want, runGatedHook(t, gatedHit{hitsOnTarget: hits, uniqueTargets: 1}, gate),
			"hit %d", hits)
	}
}

func TestOnlyAoETagKeepsAHookToItsOwnAoE(t *testing.T) {
	gate := func(s *combat.HookSpec) { s.OnlyAoETag = "CausticCloud" }
	require.True(t, runGatedHook(t, gatedHit{aoeTag: "CausticCloud"}, gate))
	require.False(t, runGatedHook(t, gatedHit{aoeTag: "flame_spitter_pyre"}, gate))
	require.False(t, runGatedHook(t, gatedHit{}, gate), "a hit from no AoE must not pass")
}

// damageKindProjectile is the onlyDamageKind value for a hit a projectile delivered, as the shipped
// data authors it (Rampage's SourceKindProjectile).
const damageKindProjectile = "projectile"

func TestOnlyDamageKindMatchesDoTOrTheDelivery(t *testing.T) {
	dot := combat.ApplyDamageSignal{IsDoT: true}
	globule := combat.ApplyDamageSignal{SourceKind: combat.SourceKindProjectile}

	blast := combat.ApplyDamageSignal{SourceKind: combat.SourceKindAoE}
	for _, test := range []struct {
		kind                string
		dot, globule, blast bool
	}{
		{combat.DamageKindDoT, true, false, false},
		{damageKindProjectile, false, true, false},
		{"", true, true, true},
	} {
		require.Equal(t, test.dot, combat.DamageKindAllows(test.kind, dot), "%q on a DoT tick", test.kind)
		require.Equal(t, test.globule, combat.DamageKindAllows(test.kind, globule), "%q on a globule", test.kind)
		require.Equal(t, test.blast, combat.DamageKindAllows(test.kind, blast), "%q on a blast", test.kind)
	}
}

// On-crit hooks keep only those whose onlyDamageKind matches the crit, each bound to its own context.
func TestOnCritHooksFilterByDamageKind(t *testing.T) {
	blast := combat.HookSpec{Kind: combat.HookApplyDamage, Damage: 1, Tag: "blast"}
	globuleBlast, burnBlast := blast, blast
	globuleBlast.OnlyDamageKind = damageKindProjectile
	burnBlast.OnlyDamageKind = combat.DamageKindDoT

	kit := combat.AbilityKit{
		AbilityID: "crit_kind_test",
		// Every hit crits, a DoT tick too.
		Crit:   combat.CritConfig{Chance: 1, Multiplier: 2, DotsCanCrit: true},
		OnCrit: cardinal.ListOf(globuleBlast, burnBlast, combat.HookSpec{Kind: combat.HookApplyStun, DurationSec: 1}),
	}

	// critHooks deals one critical hit and returns the on-crit hooks it queued, oldest first.
	critHooks := func(t *testing.T, hit combat.ApplyDamageSignal) []combat.DelayedHook {
		t.Helper()

		w := newCombatWorld(t, combat.Config{})
		hit.Caster = spawnPlayer(w, w.Player("caster"), "Caster", 100)
		hit.Target = spawnEnemy(w, "slime", 1000, combat.Position{X: 1})
		hit.Damage = 10
		hit.EntityType = combat.EntityTypeEnemy
		hit.Kit, hit.HasKit, hit.Crit = kit, true, kit.Crit

		cardinaltest.SendSignal(w, hit)
		w.Tick()

		damage := cardinaltest.Events[combat.DamageApplied](w)
		require.Len(t, damage, 1)
		require.True(t, damage[0].IsCrit, "premise: the hit crit")

		var queued []combat.DelayedHook
		for hook := range cardinaltest.GetSingleton[combat.DelayedQueue](w).Hooks.Values() {
			queued = append(queued, hook)
		}

		return queued
	}

	hooks := critHooks(t, combat.ApplyDamageSignal{SourceKind: combat.SourceKindProjectile})
	require.Len(t, hooks, 2, "a globule crit keeps the projectile hook and the ungated one")
	require.Equal(t, damageKindProjectile, hooks[0].Context.Spec.OnlyDamageKind)

	for i, kept := range []int{0, 2} {
		require.Equal(t, kit.OnCrit.At(kept), hooks[i].Context.Spec, "context %d bound to the wrong hook", i)
		require.Equal(t, combat.TriggerOnCrit, hooks[i].Context.Trigger)
	}

	hooks = critHooks(t, combat.ApplyDamageSignal{IsDoT: true})
	require.Len(t, hooks, 2, "a DoT crit keeps the dot hook and the ungated one")
	require.Equal(t, combat.DamageKindDoT, hooks[0].Context.Spec.OnlyDamageKind)
	require.Equal(t, kit.OnCrit.At(2), hooks[1].Context.Spec)
}
