package combat_test

// Ported from Rampage's shards/gameplay/internal/abilities/systems/arc_lethal_crit_wiring_test.go.
//
// Rampage registers three systems in production order; the port always runs its whole schedule,
// which has them in the same order. The port runs no arc hook, so the OnCrit hook rides in the kit
// under Rampage's name for the kind: the delayed queue re-injects it all the same, and the executor
// then drops it. The surviving case also reads the damage the crit dealt.

import (
	"testing"

	"github.com/argus-labs/world-engine/pkg/next/cardinal"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/cardinaltest"
	"github.com/argus-labs/world-engine/pkg/next/examples/rampage/combat"
)

// arcHookKind is Rampage's arc hook, which the port has no handler for.
const arcHookKind combat.HookKind = "arc"

// newArcCritWiringWorld stands up a world with the systems that carry a crit hit through to its
// deferred hook, in production order:
//
//  1. DelayedEventQueueSystem flushes early in each tick, re-injecting hooks enqueued late in the
//     previous tick: the one tick of latency the persistent queue exists for.
//  2. DamageProcessingSystem consumes ApplyDamageSignal, rolls the crit, applies the damage, and
//     enqueues the OnCrit arc hook via the queue for every crit (lethal or not).
//  3. EnemyCleanupSystem consumes EnemyDeathSignal later in the SAME tick and destroys the entity.
//
// This test pins that OnCrit still fires on a lethal crit: the lethality gate that used to drop
// every OnCrit hook on a kill was removed so Flashpoint's burst and Critical Fork still fire.
func newArcCritWiringWorld(t *testing.T) *cardinaltest.World {
	t.Helper()

	return newCombatWorld(t, combat.Config{})
}

// onCritArcKillTrigger is the minimal kit that makes a crit enqueue one OnCrit arc hook: an arc
// hook in the OnCrit list, which the queue re-injects next tick as an ExecuteHookSignal.
func onCritArcKillTrigger() combat.AbilityKit {
	return combat.AbilityKit{
		AbilityID: "lightning_arc",
		OnCrit:    cardinal.ListOf(combat.HookSpec{Kind: arcHookKind}),
	}
}

// seedArcCritEnemy creates an enemy with the components damage to an enemy reads (Health, EnemyTag,
// Position; EnemyStats is zero-valued) and returns its entity.
func seedArcCritEnemy(t *testing.T, w *cardinaltest.World, hp int) cardinal.Entity {
	t.Helper()

	return w.Spawn("world",
		combat.Health{HP: hp, MaxHP: hp, BaseMaxHP: hp},
		combat.EnemyTag{Type: "test_mob"},
		combat.EnemyStats{},
		combat.Position{X: 3, Y: 4, Altitude: 1},
	)
}

// emitArcCritDamage emits an ApplyDamageSignal that always crits (chance 2.0 = two guaranteed
// tiers; the multiplier is > 1). With base Damage 10 and a 2.0 multiplier the two-tier additive crit
// amplifies to 1 + 2*(2-1) = 3, so the effective hit is 30. A target with HP > 30 survives; HP <= 30
// dies this tick. Caster is 0 so the wildcard lookup and the delayed-queue caster-exists guard are
// both bypassed, isolating the OnCrit path.
func emitArcCritDamage(w *cardinaltest.World, target cardinal.Entity, trigger combat.AbilityKit) {
	cardinaltest.SendSignal(w, combat.ApplyDamageSignal{
		Target:     target,
		Damage:     10,
		EntityType: combat.EntityTypeEnemy,
		Crit:       combat.CritConfig{Chance: 2.0, Multiplier: 2.0},
		Kit:        trigger,
		HasKit:     true,
	})
}

// onCritArcHooks filters the last tick's ExecuteHookSignals down to the OnCrit arc hooks: kind arc
// with trigger on_crit. OnKill arc hooks (trigger on_kill) are excluded so a kill-triggered chain,
// which is supposed to fire on a lethal hit, does not mask the OnCrit hook this test asserts.
func onCritArcHooks(events []combat.ExecuteHookSignal) []combat.ExecuteHookSignal {
	var out []combat.ExecuteHookSignal

	for _, ev := range events {
		if ev.Context.Spec.Kind == arcHookKind && ev.Context.Trigger == combat.TriggerOnCrit {
			out = append(out, ev)
		}
	}

	return out
}

// TestLethalCritWiring_OnCritFiresOnLethalCrits is the end-to-end regression guard for the
// lethal-crit OnCrit behavior. It drives the real DamageProcessingSystem, EnemyCleanupSystem and
// DelayedEventQueueSystem across two ticks with a guaranteed crit whose kit carries an OnCrit arc
// hook, and asserts:
//
//   - A SURVIVING crit enqueues exactly one OnCrit arc hook, which the queue re-injects next tick
//     as an ExecuteHookSignal naming the still-alive target: the happy path.
//   - An OVERKILL lethal crit STILL enqueues the OnCrit arc hook: the lethality gate that used to
//     drop every OnCrit hook on a kill was removed so Flashpoint's burst and Critical Fork keep
//     firing. The enemy is destroyed this tick by EnemyCleanupSystem.
//   - An EXACT-LETHAL crit (damage == HP, overkill 0) also fires OnCrit for the same reason.
func TestLethalCritWiring_OnCritFiresOnLethalCrits(t *testing.T) {
	// Two guaranteed crit tiers amplify Damage 10 by 1 + 2*(2-1) = 3 -> effective 30.
	const critAmplified = 30

	cases := []struct {
		name   string
		hp     int
		lethal bool
	}{
		{"surviving crit fires the OnCrit arc hook for the alive target", 50, false},
		{"overkill lethal crit still fires the OnCrit arc hook", 20, true},
		{"exact-lethal crit still fires the OnCrit arc hook", critAmplified, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w := newArcCritWiringWorld(t)

			target := seedArcCritEnemy(t, w, tc.hp)
			emitArcCritDamage(w, target, onCritArcKillTrigger())

			// Tick 1: DelayedEventQueueSystem (empty) -> DamageProcessingSystem rolls the crit,
			// applies 30 damage, and enqueues the OnCrit arc hook via the queue (lethal or not).
			// EnemyCleanupSystem destroys the target if the hit was lethal.
			w.Tick()

			if !tc.lethal {
				assertEnemyTookCrit(t, w, target, tc.hp-critAmplified)
			}

			// Tick 2: the queue flushes and re-injects the enqueued OnCrit hook as an
			// ExecuteHookSignal, for every case, since the gate was removed.
			w.Tick()

			critArc := onCritArcHooks(cardinaltest.Signals[combat.ExecuteHookSignal](w))
			assertOnCritFired(t, critArc, target)

			if tc.lethal {
				assertEnemyDestroyed(t, w, target)
			} else {
				assertEnemyAlive(t, w, target)
			}
		})
	}
}

// assertEnemyTookCrit verifies the surviving target is left with wantHP after the amplified hit.
func assertEnemyTookCrit(t *testing.T, w *cardinaltest.World, target cardinal.Entity, wantHP int) {
	t.Helper()

	if got := mustGet[combat.Health](t, w, target).HP; got != wantHP {
		t.Fatalf("surviving crit left the target at %d HP, want %d", got, wantHP)
	}
}

// assertEnemyDestroyed verifies EnemyCleanupSystem destroyed the lethal hit's target this tick.
func assertEnemyDestroyed(t *testing.T, w *cardinaltest.World, target cardinal.Entity) {
	t.Helper()

	if w.Alive(target) {
		t.Fatalf("lethal crit left the target alive; EnemyCleanupSystem must destroy it the same tick")
	}
}

// assertOnCritFired verifies the OnCrit arc hook was enqueued and names the crit's target.
func assertOnCritFired(t *testing.T, critArc []combat.ExecuteHookSignal, target cardinal.Entity) {
	t.Helper()

	if len(critArc) != 1 {
		t.Fatalf("crit produced %d OnCrit arc hook(s), want exactly 1 (OnCrit fires on lethal "+
			"and surviving crits alike; first ctx target=%d)", len(critArc), firstTarget(critArc))
	}

	if got := critArc[0].Context.Target; got != target {
		t.Fatalf("OnCrit arc hook names target %d, want the crit's target %d", got, target)
	}
}

// assertEnemyAlive verifies a surviving crit does not destroy the target this tick.
func assertEnemyAlive(t *testing.T, w *cardinaltest.World, target cardinal.Entity) {
	t.Helper()

	if !w.Alive(target) {
		t.Fatalf("surviving crit destroyed the target; a hit that leaves HP above zero " +
			"must not trigger EnemyCleanupSystem")
	}
}

// firstTarget returns the first hook's target for a failure message, or 0 when empty.
func firstTarget(hooks []combat.ExecuteHookSignal) cardinal.Entity {
	if len(hooks) == 0 {
		return 0
	}

	return hooks[0].Context.Target
}
