package combat_test

// Ported from Rampage's shards/gameplay/internal/abilities/systems/stack_count_threshold_e2e_test.go.
//
// Rampage applies the stacks to a StackState by hand and calls fireStackThreshold; here the
// applyStacks hooks go through StackHookSystem in one tick, which applies them and queues the
// payoff, and the payoff's context is read from DelayedQueue.
//
// The payoff of Rampage's test is authored as "damage": "$ctx.StackCount". A HookSpec holds a
// number, not an expression, and resolving one needs hook_context_resolver.go, which is not ported.
// So the test stops one step short of the damage: it asserts the stack count the payoff carries,
// which is the value that expression reads.

import (
	"testing"

	"github.com/argus-labs/world-engine/pkg/next/cardinal"
	"github.com/argus-labs/world-engine/pkg/next/examples/rampage/combat"
)

// An on_stack_threshold applyDamage payoff that scales with the stack count must scale on the
// threshold multiple the count crossed, not the post-apply (or post-MaxStacks-cap) final count.
// This drives the real production pipeline: StackState.Apply -> the queued payoff ->
// HookContext.StackCount.
func TestCountAtThresholdE2E(t *testing.T) {
	kit := combat.AbilityKit{OnStackThreshold: cardinal.ListOf(
		combat.HookSpec{Kind: combat.HookApplyDamage, StackKey: "test_stack"},
	)}

	// fire lands the given applications of test_stack on one enemy in one tick and returns the
	// context of the payoff they queued.
	fire := func(t *testing.T, applications ...combat.HookSpec) combat.HookContext {
		t.Helper()

		w := newCombatWorld(t, combat.Config{})
		caster := spawnPlayer(w, w.Player("caster"), "Caster", 100)
		target := spawnEnemy(w, "slime", 100, combat.Position{X: 1})

		for _, spec := range applications {
			spec.Kind = combat.HookApplyStacks
			spec.StackKey = "test_stack"
			spec.DurationSec = 5 // 100 ticks
			sendHook(w, combat.HookContext{Caster: caster, Target: target, Kit: kit, HasKit: true, Spec: spec})
		}

		w.Tick()

		queued := delayedHooksOf(w)
		if len(queued) != 1 {
			t.Fatalf("queued %d payoffs, want 1", len(queued))
		}

		return queued[0].Context
	}

	// Case A: overshoot. Count 4->6 at threshold 5 crosses 5; the payoff's StackCount must be 5, not 6.
	t.Run("A_overshoot_damage", func(t *testing.T) {
		hookCtx := fire(t,
			combat.HookSpec{StackCount: 4, StackThreshold: 5},
			combat.HookSpec{StackCount: 2, StackThreshold: 5},
		)
		t.Logf("pipeline: StackCount=%d", hookCtx.StackCount)

		if hookCtx.StackCount != 5 {
			t.Fatalf("StackCount=%d, want 5 (the crossed multiple)", hookCtx.StackCount)
		}
	})

	// Case C: cap-clipped. Apply 12 capped to 8 at threshold 5 crosses 5; the payoff's StackCount
	// must be 5, not the capped count 8 that was never at the threshold.
	t.Run("C_cap_damage", func(t *testing.T) {
		hookCtx := fire(t, combat.HookSpec{StackCount: 12, MaxStacks: 8, StackThreshold: 5})
		t.Logf("pipeline: StackCount=%d", hookCtx.StackCount)

		if hookCtx.StackCount != 5 {
			t.Fatalf("StackCount=%d, want 5 (the crossed multiple)", hookCtx.StackCount)
		}
	})

	// Happy path: a +1 application landing exactly on a multiple is unaffected by the fix —
	// the crossed multiple equals the final count, and the payoff reads the threshold.
	t.Run("happy_single_apply_unchanged", func(t *testing.T) {
		hookCtx := fire(t,
			combat.HookSpec{StackCount: 2, StackThreshold: 3},
			combat.HookSpec{StackCount: 1, StackThreshold: 3},
		)
		t.Logf("pipeline: StackCount=%d", hookCtx.StackCount)

		if hookCtx.StackCount != 3 {
			t.Fatalf("StackCount=%d, want 3 (the crossed multiple on a single +1 apply)", hookCtx.StackCount)
		}
	})
}
