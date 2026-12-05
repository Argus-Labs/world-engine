package combat_test

// Ported from Rampage's shards/gameplay/internal/abilities/systems/arc_rising_voltage_test.go.
//
// Rising Voltage is the arc code's, like Terminal Discharge: arc_request_system.go writes each
// hop's bonus into the damageMultiplier of the on_arc_hit applyDamage hook. As in
// arc_terminal_discharge_test.go the hooks the arc code raised are a fixture dumped from Rampage
// (zz_dump_d_test.go), and the port asserts the damage its own ResolveHookRawDamage makes of them.

import (
	"testing"

	"github.com/argus-labs/world-engine/pkg/next/examples/rampage/combat"
)

func TestArcRisingVoltageScalesEachHopIncludingReturns(t *testing.T) {
	t.Parallel()

	// The dumped hooks are the five hits of a chain over the targets 1, 2, 1, 2, 1.
	for i := range 5 {
		want := 20 * (1 + float32(i)*0.05)

		_, damage, _ := combat.ResolveHookRawDamage(combat.HookContext{
			Spec: arcHitSpec(t, "d_arc_rising_voltage_chain", i),
		})
		if !arcDamageNearly(damage, want) {
			t.Errorf("hop %d: damage %v, want %v", i, damage, want)
		}
	}
}

func TestArcRisingVoltageComposesWithTerminalDischarge(t *testing.T) {
	t.Parallel()

	// The dumped hook is hop 3 of a chain with 2 bounces unused, both milestones folded in.
	_, damage, _ := combat.ResolveHookRawDamage(combat.HookContext{
		Spec: arcHitSpec(t, "d_arc_rising_voltage_terminal_discharge", 0),
	})
	if !arcDamageNearly(damage, 20*1.15*1.6) {
		t.Fatalf("combined damage %v, want %v", damage, 20*1.15*1.6)
	}
}
