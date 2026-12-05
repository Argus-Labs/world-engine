package combat_test

// Ported from Rampage's shards/gameplay/internal/abilities/systems/damage_processing_metering_test.go.
//
// It verifies the cross-system wiring between DamageProcessingSystem and MetricTrackingSystem for
// the zero-caster damage case: an exploding-mob blast deliberately leaves its caster at 0 so its
// delayed hook survives the mob's same-tick destruction, and that zero then flows through the
// damage to the player into the metering signal. Before Rampage's fix the metering event was gated
// on a non-zero caster, so the blast hit a player (HP down, damage number up) but the player's
// DamageReceived was silently undercounted.
//
// Rampage builds a world of four systems with a driver and an inspector; here one ApplyDamageSignal
// goes through a whole tick and the components are read afterwards. Rampage's CombatMetric also
// keeps damage per ability, which the port's Metric does not: those assertions are made on
// DamageAppliedSignal, the event such an entry is counted from (its source, ability and amount).

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/pkg/next/cardinal"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/cardinaltest"
	"github.com/argus-labs/world-engine/pkg/next/examples/rampage/combat"
)

const (
	// blastDamage is the damage amount each scenario applies to the target player.
	blastDamage = 50.0
	// blastAbilityID is the authored ability id of the exploding-mob blast, carried onto the
	// zero-caster damage event exactly as the real detonation path does.
	blastAbilityID = "exploding_mob_blast"
	// testCasterAbilityID labels the nonzero-caster hit so its per-ability metric can be asserted.
	testCasterAbilityID = "test_caster_ability"

	casterModeZero   = "zero-caster"
	casterModePlayer = "nonzero-caster"

	meteringTargetHP = 100
)

// damageMeteringScenario drives one ApplyDamageSignal through the wiring with a chosen caster
// attribution so the same harness covers the fixed and the regression-guard cases.
type damageMeteringScenario struct {
	casterMode      string
	sourceAbilityID string
}

// damageMeteringResult is what one scenario left behind: the two entities' metrics and the
// metering signals of the tick.
type damageMeteringResult struct {
	target, caster             combat.Metric
	targetEntity, casterEntity cardinal.Entity
	metered                    []combat.DamageAppliedSignal
}

// runDamageMeteringWiring sends the scenario's damage and ticks once: DamageProcessingSystem
// applies the player's HP loss and sends the DamageAppliedSignal that meters the hit,
// MetricTrackingSystem credits DamageDealt (gated on a nonzero source) and DamageReceived
// (unconditional), and PlayerHealthSystem takes the HP.
func runDamageMeteringWiring(t *testing.T, sc damageMeteringScenario) damageMeteringResult {
	t.Helper()

	w := newCombatWorld(t, combat.Config{})

	// Target is a full player so the damage can resolve it, with a real HP pool so the hit lands
	// and is metered rather than clamped away by the early-returns that guard invulnerability and
	// pet shields.
	target := spawnPlayer(w, w.Player("target"), "Target", meteringTargetHP)

	// Caster carries a PlayerTag and a Metric and nothing else of a player (no Stats, no buffs, no
	// wildcards), so it is creditable for DamageDealt by MetricTrackingSystem while
	// DamageProcessingSystem has no caster multiplier or wildcard to scale the hit by. For the
	// zero-caster scenario the event's Caster is 0 and this bystander simply proves nobody is
	// credited DamageDealt for an ownerless hit.
	caster := w.Spawn("world", combat.PlayerTag{}, combat.Metric{})

	event := combat.ApplyDamageSignal{
		Target:          target,
		Damage:          blastDamage,
		EntityType:      combat.EntityTypePlayer,
		SourceAbilityID: sc.sourceAbilityID,
		SourceKind:      combat.SourceKindAoE,
	}
	if sc.casterMode == casterModePlayer {
		event.Caster = caster
	} else {
		// The blast's ownerless damage.
		event.Caster = 0
	}

	cardinaltest.SendSignal(w, event)
	w.Tick()

	targetMetric, ok := cardinaltest.Get[combat.Metric](w, target)
	require.True(t, ok, "target player must carry its combat metrics after the hit")

	casterMetric, ok := cardinaltest.Get[combat.Metric](w, caster)
	require.True(t, ok, "caster entity must carry its combat metrics after the hit")

	require.Equal(t, meteringTargetHP-int(blastDamage), mustGet[combat.Health](t, w, target).HP,
		"the hit must take the target's HP")

	return damageMeteringResult{
		target:       targetMetric,
		caster:       casterMetric,
		targetEntity: target,
		casterEntity: caster,
		metered:      cardinaltest.Signals[combat.DamageAppliedSignal](w),
	}
}

// TestEmitDamageApplied_ZeroCasterBlastCreditsDamageReceived is the regression test for the
// exploding-mob blast metering bug. It wires the real DamageProcessingSystem and
// MetricTrackingSystem end to end and asserts that a zero-caster hit on a player credits that
// player's DamageReceived (the fix). Before the fix, the guard on the metering event dropped it
// when the caster was 0, so DamageReceived was never incremented even though HP was reduced. It
// also asserts the blast stays orphan-credited: nobody's DamageDealt grows for an ownerless hit.
func TestEmitDamageApplied_ZeroCasterBlastCreditsDamageReceived(t *testing.T) {
	got := runDamageMeteringWiring(t, damageMeteringScenario{
		casterMode:      casterModeZero,
		sourceAbilityID: blastAbilityID,
	})

	require.Equal(t, int(blastDamage), got.target.DamageReceived,
		"target DamageReceived must equal the damage applied even when Caster is 0")
	require.Equal(t, 0, got.target.DamageDealt,
		"the target must not be credited DamageDealt for damage it took")
	// The metering event of the hit names no source, so there is nobody to keep a per-ability
	// entry for: neither the target nor the bystander.
	require.Len(t, got.metered, 1, "the zero-caster hit must still be metered, once")
	require.True(t, got.metered[0].Source.IsZero(),
		"no per-ability entry should be recorded on the target of a zero-caster hit")
	require.Equal(t, got.targetEntity, got.metered[0].Target)
	require.Equal(t, int(blastDamage), got.metered[0].Amount)
	require.Equal(t, blastAbilityID, got.metered[0].SourceAbilityID)
	// Orphan-credited by design: a zero-caster hit credits nobody's DamageDealt. This is enforced
	// downstream by MetricTrackingSystem's source gate, not by suppressing the event upstream,
	// which is exactly the drop this fix removed.
	require.Equal(t, 0, got.caster.DamageDealt,
		"zero-caster blast must not credit DamageDealt to any player (orphan-credited)")
	require.Equal(t, 0, got.caster.DamageReceived,
		"the caster entity must not take damage for its own outgoing hit")
	require.NotEqual(t, got.casterEntity, got.metered[0].Source,
		"no per-ability damage should be recorded for an ownerless hit")
}

// TestEmitDamageApplied_NonzeroCasterCreditsBothSides guards the ordinary attributed-damage
// path against regression: a nonzero caster's hit still credits the caster's DamageDealt (and
// its per-ability metric) AND the target's DamageReceived, so dropping the caster gate on event
// emission did not change attributable metering.
func TestEmitDamageApplied_NonzeroCasterCreditsBothSides(t *testing.T) {
	got := runDamageMeteringWiring(t, damageMeteringScenario{
		casterMode:      casterModePlayer,
		sourceAbilityID: testCasterAbilityID,
	})

	require.Equal(t, int(blastDamage), got.target.DamageReceived,
		"target DamageReceived must equal the damage applied for an attributed hit")
	require.Equal(t, 0, got.target.DamageDealt,
		"the target must not be credited DamageDealt for damage it took")
	require.Equal(t, int(blastDamage), got.caster.DamageDealt,
		"nonzero caster must be credited DamageDealt for its outgoing hit")
	require.Equal(t, 0, got.caster.DamageReceived,
		"the caster must not take damage for its own outgoing hit")
	// The per-ability entry: the metering event names the caster and the hit ability, with the
	// damage dealt.
	require.Len(t, got.metered, 1)
	require.True(t,
		got.metered[0].Source == got.casterEntity && got.metered[0].SourceAbilityID == testCasterAbilityID,
		"nonzero caster's per-ability entry must be recorded for the hit ability")
	require.Equal(t, int(blastDamage), got.metered[0].Amount,
		"nonzero caster's per-ability DamageDealt must be recorded for the hit ability")
}
