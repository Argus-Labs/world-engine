package combat_test

// Ported from Rampage's shards/gameplay/internal/abilities/systems/rend_hook_system_test.go.
//
// Rampage folds the Gale Rend upgrade into the shipped Windbiter and hands its rend hook straight to
// RendHookSystem. The fold is not ported: the folded weapon was built in Rampage as its test builds
// it and its on-hit hooks written to testdata/shipped_hooks.json ("instance:c_windbiter_gale_rend").
// Here each pass goes in at the executor and through a whole tick, and the echo the detonation
// queued is read from DelayedQueue right after the tick of the return pass, before it runs.
//
// A mark is a component the outbound pass puts on the enemy and the return pass takes off, where
// Rampage keeps a RendMark on every enemy and zeroes its deadline.

import (
	"testing"

	"github.com/argus-labs/world-engine/pkg/next/cardinal/cardinaltest"
	"github.com/argus-labs/world-engine/pkg/next/examples/rampage/combat"
)

// galeRendWindbiter is the dumped instance of windbiter with upgrade_windbiter_evo_rend folded in.
const galeRendWindbiter = "c_windbiter_gale_rend"

// Gale Rend's card promises that a marked enemy takes double on-hit effects from the return pass.
// The ordinary return hit always lands through the projectile's own on-hit hooks, so the
// detonation may add only the difference: normal hit + rend echo = 2x the normal hit.
func TestGaleRendMarkedReturnDoublesTheHit(t *testing.T) {
	t.Parallel()

	onHit := instanceHooks(t, galeRendWindbiter, "OnProjectileHit")

	hit, ok := firstHook(onHit, "applyDamage")
	if !ok {
		t.Fatal("windbiter has no on-hit applyDamage")
	}

	rend, ok := firstHook(onHit, "rend")
	if !ok {
		t.Fatal("Gale Rend did not add its rend hook")
	}

	w := newCombatWorld(t, combat.Config{})
	caster := spawnPlayer(w, w.Player("caster"), "Caster", 100)
	enemy := spawnEnemy(w, "slime", 100, combat.Position{X: 1})
	pass := combat.HookContext{
		Caster: caster, Target: enemy, HasKit: true, Spec: shippedSpec(t, rend.key),
		Kit: combat.AbilityKit{
			AbilityID:       "windbiter",
			OnProjectileHit: instanceHookList(t, galeRendWindbiter, "OnProjectileHit"),
		},
	}

	sendHook(w, pass)
	w.Tick()

	if mark, marked := cardinaltest.Get[combat.RendMark](w, enemy); !marked || mark.UntilTick == 0 {
		t.Fatalf("the outbound pass did not mark: %+v", mark)
	}

	pass.IsReturning = true
	sendHook(w, pass)
	w.Tick()

	if mark, marked := cardinaltest.Get[combat.RendMark](w, enemy); marked {
		t.Fatalf("the return pass did not detonate: %+v", mark)
	}

	ordinary := pass
	ordinary.Spec = shippedSpec(t, hit.key)

	_, normal, _ := combat.ResolveHookRawDamage(ordinary)
	if normal <= 0 {
		t.Fatalf("the ordinary hit resolves to %g, want a positive damage", normal)
	}

	total := normal

	for _, queued := range delayedHooksOf(w) {
		if queued.Context.Spec.Kind == combat.HookApplyDamage {
			_, echo, _ := combat.ResolveHookRawDamage(queued.Context)
			total += echo
		}
	}

	if diff := total - 2*normal; diff > 1e-3 || diff < -1e-3 {
		t.Fatalf("marked return dealt %gx the %g normal hit; the Gale Rend card promises 2x", total/normal, normal)
	}
}
