package combat_test

// Ported from Rampage's shards/gameplay/internal/abilities/systems/arc_terminal_discharge_test.go.
//
// Terminal Discharge is the arc code's: arc_request_system.go works out the last hit's bonus for
// unused bounces and writes it into the damageMultiplier of the on_arc_hit applyDamage hook it
// hands to the executor. The port has no arc code. What it has is the resolver that turns that hook
// into damage, and two of the tests here end in it.
//
// For those two the arc's step is a fixture: zz_dump_d_test.go, in the Rampage copy, builds the
// Lightning Arc instance with the milestone folded in exactly as the Rampage test does, runs the
// arc code on it and writes down the hook that comes out (testdata/shipped_hooks.json, keys
// "instance:d_arc_..."). The port resolves those hooks with its own ResolveHookRawDamage and
// asserts the damage the Rampage test asserts. The tests that stop at the arc code are M12b.

import (
	"fmt"
	"testing"

	"github.com/argus-labs/world-engine/pkg/next/examples/rampage/combat"
)

// arcHitSpec returns the on_arc_hit applyDamage hook the arc chain raised for one hit, as dumped
// from Rampage under the instance's name. The parameters the arc code reads to work out its bonus
// stay behind: the port's resolver takes the bonus from the damageMultiplier the arc code wrote.
func arcHitSpec(t *testing.T, instance string, hit int) combat.HookSpec {
	t.Helper()

	return shippedSpec(t, fmt.Sprintf("instance:%s/OnArcHit/%d", instance, hit),
		"damagePerUnusedBounce", "damagePerBounce", "damagePerBounceCap")
}

// arcDamageNearly is Rampage's nearlyEqual.
func arcDamageNearly(got, want float32) bool {
	d := got - want
	return d < 1e-4 && d > -1e-4
}

func TestArcTerminalDischargeUncappedDamage(t *testing.T) {
	t.Parallel()

	// Existing damage upgrades and reduced-damage chains must compose with the bonus: the dumped
	// hook has damage 20, no power term and an authored damageMultiplier of 1.2.
	for _, tc := range []struct {
		unused int
		want   float32
	}{{0, 24}, {1, 31.2}, {2, 38.4}, {3, 45.6}, {50, 384}} {
		ctx := combat.HookContext{
			Spec: arcHitSpec(t, fmt.Sprintf("d_arc_terminal_discharge_unused_%d", tc.unused), 0),
		}

		_, got, _ := combat.ResolveHookRawDamage(ctx)
		if !arcDamageNearly(got, tc.want) {
			t.Errorf("%d unused: damage %v, want %v", tc.unused, got, tc.want)
		}

		ctx.OnHitEffectMult = 0.4

		_, reduced, _ := combat.ResolveHookRawDamage(ctx)
		if !arcDamageNearly(reduced, tc.want*0.4) {
			t.Errorf("%d unused: mini-chain damage %v, want %v", tc.unused, reduced, tc.want*0.4)
		}
	}
}

func TestArcChainBonusOnlyHitsTheLastTarget(t *testing.T) {
	t.Parallel()

	// The dumped hooks are the hits of a chain that found count targets out of 4, in order.
	for _, count := range []int{1, 2, 3, 4} {
		for i := range count {
			want := float32(20)
			if i == count-1 {
				want *= 1 + float32(4-count)*0.3
			}

			spec := arcHitSpec(t, fmt.Sprintf("d_arc_terminal_discharge_chain_of_%d", count), i)

			_, got, _ := combat.ResolveHookRawDamage(combat.HookContext{Spec: spec})
			if !arcDamageNearly(got, want) {
				t.Errorf("chain of %d, hit %d: damage %v, want %v", count, i, got, want)
			}
		}
	}
}
