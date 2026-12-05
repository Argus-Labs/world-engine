package combat_test

// Ported from Rampage's shards/gameplay/internal/abilities/systems/arc_critical_fork_test.go.
//
// The test follows a critical hit of Lightning Arc with the Critical Fork milestone to the arc
// request it ends in. Its first leg is in the port: buildOnCritHookContexts, here
// DamageProcessingSystem's scheduleOnCritHooks, makes one hook context per on-crit hook, aimed at
// the hit enemy where it stands, with a kit that can not crit-trigger again. The rest is the arc
// code's reading of that context (buildArcRequest, arcOriginVisited, buildInitialArcHop) and the
// upgrade fold that authors the hook, neither in the port.
//
// Rampage calls the unexported function with a hand-made damage event. Here a real critical hit
// goes through DamageProcessingSystem and the context is read off the delayed queue it is put on.
// The port runs no arc hook and its kit has no on_arc_hit list, so the kit carries the fork under
// Rampage's name for the kind, and the damage hook the strike must keep sits in another list.

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/pkg/next/cardinal"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/cardinaltest"
	"github.com/argus-labs/world-engine/pkg/next/examples/rampage/combat"
)

func TestCriticalForkCreatesOneDeferredStrikeFromTheHitEnemy(t *testing.T) {
	w := newCombatWorld(t, combat.Config{})
	caster := spawnPlayer(w, w.Player("caster"), "Caster", 100)
	hit := spawnEnemy(w, "fork_target", 1000, combat.Position{X: 3, Y: 4, Altitude: 1})

	// Lightning Arc as Critical Fork leaves it: one OnCrit arc hook beside the damage hook.
	fork := combat.HookSpec{Kind: combat.HookKind("arc"), Tag: "lightning_arc_critical_fork"}
	kit := combat.AbilityKit{
		AbilityID:       "lightning_arc",
		Crit:            combat.CritConfig{Chance: 1, Multiplier: 2},
		OnProjectileHit: cardinal.ListOf(combat.HookSpec{Kind: combat.HookApplyDamage, Damage: 18.75}),
		OnCrit:          cardinal.ListOf(fork),
	}

	// A certain crit: 5 doubles to the 10 Rampage's test passes as the hit's damage.
	cardinaltest.SendSignal(w, combat.ApplyDamageSignal{
		Target:     hit,
		Caster:     caster,
		Damage:     5,
		EntityType: combat.EntityTypeEnemy,
		Kit:        kit,
		HasKit:     true,
		Crit:       kit.Crit,
	})
	w.Tick()

	applied := cardinaltest.Events[combat.DamageApplied](w)
	require.Len(t, applied, 1)
	require.True(t, applied[0].IsCrit, "the hit is a critical hit")

	queued := cardinaltest.GetSingleton[combat.DelayedQueue](w).Hooks
	if queued.Len() != 1 {
		t.Fatalf("got %d hooks and contexts, want one each", queued.Len())
	}

	ctx := queued.At(0).Context
	if !sameSpec(ctx.Spec, fork) {
		t.Fatalf("the context carries the hook %+v, want the fork %+v", ctx.Spec, fork)
	}

	// What the arc request takes from the context as it is: the trigger and the target.
	if ctx.Trigger != combat.TriggerOnCrit || ctx.Target != hit || ctx.Caster != caster ||
		ctx.EntityType != combat.EntityTypeEnemy || ctx.ContextDamage != 10 {
		t.Fatalf("unexpected critical strike context: %+v", ctx)
	}

	if ctx.Kit.OnProjectileHit.Len() == 0 || ctx.Kit.OnCrit.Len() != 0 {
		t.Fatal("deferred strike lost its damage hook or retained recursive OnCrit hooks")
	}

	// The strike is drawn leaving the hit enemy: the context places the target where it stands.
	if want := (combat.TargetPoint{X: 3, Y: 4, Altitude: 1}); ctx.TargetPos != want {
		t.Fatalf("critical strike visual starts at %+v, want %+v", ctx.TargetPos, want)
	}
}
