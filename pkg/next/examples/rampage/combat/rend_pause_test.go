package combat_test

// Ported from Rampage's shards/gameplay/internal/abilities/systems/rend_pause_test.go.
//
// As in rend_hook_system_test.go, the Windbiter with Gale Rend folded in is the instance dumped from
// Rampage, each pass goes in at the executor and through a whole tick, and the echo is read from
// DelayedQueue right after the tick of the return pass.
//
// Rampage pauses by phase (disconnect_hold, boss_intro). The port's GamePhase carries the one fact
// those phases share, Paused, so the two paused cases take the same path here; both are kept.

import (
	"testing"

	"github.com/argus-labs/world-engine/pkg/next/cardinal/cardinaltest"
	"github.com/argus-labs/world-engine/pkg/next/examples/rampage/combat"
)

// Uses the shipped Gale Rend upgrade and actual mark, detonation and damage-resolution code.
// Hook contacts are injected; this is not a networked/physics match reproduction.
func TestGaleRendMarkSurvivesPause(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name  string
		pause bool // false runs the case with no pause
		// late returns only after the mark's deadline has passed with combat running, so the mark must
		// have expired; it catches a bump that also runs on unpaused ticks.
		late bool
		want float32 // the marked return's damage as a multiple of the ordinary hit
	}{
		{name: "unpaused_control", want: 2},
		{name: "unpaused_return_after_expiry", late: true, want: 1},
		{name: "disconnect_hold_6_seconds", pause: true, want: 2},
		{name: "boss_intro_6_seconds", pause: true, want: 2}, // RAM-1411
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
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
			ctx := combat.HookContext{
				Caster: caster, Target: enemy, HasKit: true, Spec: shippedSpec(t, rend.key),
				Kit: combat.AbilityKit{
					AbilityID:       "windbiter",
					OnProjectileHit: instanceHookList(t, galeRendWindbiter, "OnProjectileHit"),
				},
			}

			sendHook(w, ctx)
			w.Tick()

			deadline := mustGet[combat.RendMark](t, w, enemy).UntilTick
			if deadline == 0 {
				t.Fatal("the outbound pass did not mark")
			}

			if tc.pause {
				cardinaltest.SetSingleton(w, combat.GamePhase{Paused: true})

				for range 120 {
					// Run 120 paused world steps (six seconds at the production 20 Hz rate).
					w.Tick()
				}

				cardinaltest.SetSingleton(w, combat.GamePhase{})
				// Exactly one tick later per paused tick: a double bump would also pass the 2x check.
				if got := mustGet[combat.RendMark](t, w, enemy).UntilTick; got != deadline+120 {
					t.Fatalf("after 120 paused ticks the mark runs until tick %d, want %d", got, deadline+120)
				}
			}

			if tc.late {
				for w.TickNum() <= deadline {
					w.Tick()
				}
			}

			ctx.IsReturning = true
			sendHook(w, ctx)
			w.Tick()

			ordinary := ctx
			ordinary.Spec = shippedSpec(t, hit.key)

			_, normal, _ := combat.ResolveHookRawDamage(ordinary)
			if normal <= 0 {
				t.Fatalf("the ordinary hit resolves to %g, want a positive damage", normal)
			}

			total := normal

			for _, hook := range delayedHooksOf(w) {
				if hook.Context.Spec.Kind == combat.HookApplyDamage {
					_, echo, _ := combat.ResolveHookRawDamage(hook.Context)
					total += echo
				}
			}

			t.Logf(
				"paused=%v late=%v deadline=%d return_tick=%d normal=%g marked_return=%g multiplier=%.1fx",
				tc.pause,
				tc.late,
				deadline,
				w.TickNum(),
				normal,
				total,
				total/normal,
			)

			if diff := total - tc.want*normal; diff > 1e-3 || diff < -1e-3 {
				t.Fatalf("a marked return must deal %gx the ordinary hit: 2x while the mark lives, 1x once it expires",
					tc.want)
			}
		})
	}
}
