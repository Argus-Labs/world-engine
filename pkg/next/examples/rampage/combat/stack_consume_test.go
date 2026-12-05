package combat_test

// Ported from Rampage's shards/gameplay/internal/abilities/systems/stack_consume_test.go.
//
// Rampage calls consumeStacksFromHook and fireStackThreshold directly. consumeStacksFromHook is the
// same pure function here (ConsumeStacksFromHook). The payoff is queued by StackHookSystem itself,
// so where Rampage calls fireStackThreshold the port sends the consume_stacks hook through a whole
// tick and reads what the system queued on DelayedQueue.
//
// Rampage routes consumeStacks through the applyStacks event by writing stackBehavior "consume"
// into a copy of the hook's parameters. Here consume_stacks is a hook kind of its own, so the
// consuming mode is the kind the executor dispatches and the authored hook is never rewritten.

import (
	"slices"
	"testing"

	"github.com/argus-labs/world-engine/pkg/next/cardinal"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/cardinaltest"
	"github.com/argus-labs/world-engine/pkg/next/examples/rampage/combat"
)

// delayedHooksOf returns the hooks waiting on the delayed queue, oldest first.
func delayedHooksOf(w *cardinaltest.World) []combat.DelayedHook {
	return slices.Collect(cardinaltest.GetSingleton[combat.DelayedQueue](w).Hooks.Values())
}

func TestAbilityHitConsumesStacksAndQueuesOnePayoff(t *testing.T) {
	w := newCombatWorld(t, combat.Config{})
	caster := spawnPlayer(w, w.Player("caster"), "Caster", 100)
	target := spawnEnemy(w, "slime", 100, combat.Position{X: 1})

	// Rampage's payoff is a spawnAoE, which the port does not run; any hook that names the stack is
	// a payoff, so this one is an applyDamage.
	payoffHook := combat.HookSpec{Kind: combat.HookApplyDamage, StackKey: "conductive", Damage: 30}
	kit := combat.AbilityKit{AbilityID: "detonator", OnStackThreshold: cardinal.ListOf(payoffHook)}
	ctx := combat.HookContext{
		Caster: caster, Target: target, AbilityID: "detonator", Kit: kit, HasKit: true,
		Spec: combat.HookSpec{Kind: combat.HookConsumeStacks, StackKey: "conductive"},
	}

	var built combat.StackState
	// The builder crosses the old Conductive threshold repeatedly without paying off.
	for range 7 {
		result := built.Apply(combat.StackApplication{Key: "conductive", Count: 1, DurationTicks: 100}, 0)
		if result.ThresholdsReached != 0 {
			t.Fatal("builder fired a payoff")
		}
	}

	stacks := built

	key, owner, count := combat.ConsumeStacksFromHook(&stacks, ctx, 1)
	if key != "conductive" || owner != 0 || count != 7 || stacks.Live(key, owner, 1) != 0 {
		t.Fatalf("consume = %q, %d, %d; remaining = %+v", key, owner, count, stacks)
	}

	if _, _, again := combat.ConsumeStacksFromHook(&stacks, ctx, 1); again != 0 {
		t.Fatal("repeat hit consumed the same stacks")
	}

	// The same through StackHookSystem: the enemy carries the seven stacks and the consuming ability
	// hits it twice in one tick.
	cardinaltest.Set(w, target, built)
	sendHook(w, ctx)
	sendHook(w, ctx)
	w.Tick()

	if left, ok := cardinaltest.Get[combat.StackState](w, target); ok {
		t.Fatalf("remaining = %+v", left)
	}

	hooks := delayedHooksOf(w)
	if len(hooks) != 1 {
		t.Fatalf("queued %d payoffs, want 1", len(hooks))
	}

	payoff := hooks[0]
	if payoff.Context.AbilityID != "detonator" || payoff.Context.Target != target ||
		payoff.Context.StackCount != 7 || !sameSpec(payoff.Context.Spec, payoffHook) {
		t.Fatalf("payoff context = %+v, want detonator, target %v, all 7 stacks", payoff.Context, target)
	}

	if payoff.SkipDelay {
		t.Fatal("consumer skipped authored payoff delay")
	}

	// The payoff re-enters the hook pipeline at the top of the next tick.
	w.Tick()

	if hp := mustGet[combat.Health](t, w, target).HP; hp != 70 {
		t.Fatalf("target HP = %d after the payoff, want 70", hp)
	}
}

func TestConsumeStacksHookRequiresMatchingPayoff(t *testing.T) {
	t.Parallel()

	stacks := combat.StackState{Entries: cardinal.ListOf(
		combat.StackEntry{Key: "conductive", Count: 4, UntilTick: 100})}

	ctx := combat.HookContext{
		Spec:   combat.HookSpec{Kind: combat.HookConsumeStacks, StackKey: "conductive"},
		HasKit: true,
	}
	if _, _, count := combat.ConsumeStacksFromHook(&stacks, ctx, 1); count != 0 {
		t.Fatal("consumed without a payoff")
	}

	if stacks.Live("conductive", 0, 1) != 4 {
		t.Fatal("stacks erased without a payoff")
	}
}

func TestConsumeStacksHookPrivateMinimum(t *testing.T) {
	t.Parallel()

	const caster = cardinal.Entity(7)

	consume := combat.HookSpec{
		Kind: combat.HookConsumeStacks, StackKey: "conductive", PrivateStack: true, StackThreshold: 3,
	}
	payoff := consume
	payoff.Kind = combat.HookApplyDamage

	ctx := combat.HookContext{
		Caster: caster, Spec: consume, HasKit: true,
		Kit: combat.AbilityKit{OnStackThreshold: cardinal.ListOf(payoff)},
	}

	stacks := combat.StackState{Entries: cardinal.ListOf(
		combat.StackEntry{Key: "conductive", Count: 9, UntilTick: 100},
		combat.StackEntry{Key: "conductive", Owner: caster, Count: 2, UntilTick: 100},
	)}
	if _, _, count := combat.ConsumeStacksFromHook(&stacks, ctx, 1); count != 0 {
		t.Fatal("consumed below minimum")
	}

	stacks.Apply(combat.StackApplication{Key: "conductive", Owner: caster, Count: 2, DurationTicks: 100}, 1)

	if _, owner, count := combat.ConsumeStacksFromHook(&stacks, ctx, 2); owner != caster || count != 4 {
		t.Fatalf("owner/count = %d/%d", owner, count)
	}

	if stacks.Live("conductive", 0, 2) != 9 {
		t.Fatal("private consumer erased shared stacks")
	}
}

// dispatchAlone runs HookExecutorSystem alone on one hook and returns what it dispatched.
func dispatchAlone(t *testing.T, spec combat.HookSpec) combat.DispatchedHookSignal {
	t.Helper()

	w := newCombatWorld(t, combat.Config{})
	cardinaltest.SendSignal(w, combat.ExecuteHookSignal{Context: combat.HookContext{Spec: spec}})
	cardinaltest.RunSystem[combat.HookExecutorSystem](w)

	dispatched := cardinaltest.Signals[combat.DispatchedHookSignal](w)
	if len(dispatched) != 1 {
		t.Fatalf("the executor dispatched %d hooks for a %s hook, want 1", len(dispatched), spec.Kind)
	}

	return dispatched[0]
}

func TestConsumeStacksDispatchPreservesAuthoredParameters(t *testing.T) {
	t.Parallel()

	authored := combat.HookSpec{StackKey: "conductive", StackThreshold: 3}

	kind, known := shippedHookKind("consumeStacks")
	if !known || !combat.IsDispatchableHookKind(kind) {
		t.Fatalf("consumer %q not supported by executor", kind)
	}

	consumer := authored
	consumer.Kind = kind

	out := dispatchAlone(t, consumer)
	if out.Kind != combat.HookConsumeStacks || out.Context.Spec.StackKey != "conductive" {
		t.Fatalf("consumer dispatched as %s with parameters %+v", out.Kind, out.Context.Spec)
	}

	// The consuming mode is the kind: nothing is written into the hook's own parameters.
	if !sameSpec(out.Context.Spec, consumer) || out.Context.Spec.StackBehavior != "" {
		t.Fatal("consumer mutated shared authored parameters")
	}

	builder := authored
	builder.Kind = combat.HookApplyStacks

	if out = dispatchAlone(t, builder); out.Kind != combat.HookApplyStacks || !sameSpec(out.Context.Spec, builder) {
		t.Fatal("builder context unnecessarily changed")
	}
}
