package combat_test

// Ported from Rampage's shards/gameplay/internal/abilities/systems/refresh_dot_tick_interval_test.go.
//
// refreshDoTFields is the same function here, pulled out of ApplyDotHookSystem's refresh. Its
// params carry only what a refresh writes; Rampage's also carry the fields of a new DoT, which the
// refresh does not read. In the production order the port runs, DoTTickSystem comes before the
// hook handlers, so a refresh lands at the end of the tick it is sent in: the cadence test lets
// that tick pass and then counts the refreshed DoT's 40 ticks as Rampage does.

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/pkg/next/examples/rampage/combat"
)

// refreshDotFieldsCase is a shared fixture for refreshDoTFields: a same-tagged DoT created at a
// base cadence that is later refreshed with a (potentially different) interval, matching the
// shipped scenario where a DoTTickRate wildcard granted between creation and a later refresh
// changes the tick interval.
func refreshDotFieldsCase(t *testing.T) (combat.DoT, combat.DotParams) {
	t.Helper()

	const serverTPS = combat.ServerTickRateHz

	created := combat.DoT{
		DamagePerTick:       7,
		DurationSec:         2.0,
		Source:              42,
		Target:              99,
		SourceAbilityID:     "caustic_cloud_burn",
		Kit:                 combat.AbilityKit{AbilityID: "caustic_cloud_burn"},
		Tag:                 "caustic_cloud_burn",
		StackBehavior:       combat.StackBehaviorRefresh,
		IsInfinite:          false,
		DurationTicks:       uint32(0.5 * serverTPS),
		TickInterval:        uint32(0.5 * serverTPS),
		ElapsedTickInterval: uint32(0.5 * serverTPS),
		StatusKind:          combat.StatusKindBurning,
		Crit: combat.CritConfig{
			Chance:         0.1,
			Multiplier:     1.5,
			DotsCanCrit:    true,
			HealingCanCrit: false,
		},
	}
	params := combat.DotParams{
		TickInterval:    0.5 * 0.75, // legendary DoTTickRate wildcard fold: 0.5s -> 0.375s.
		Duration:        2.0,
		SourceAbilityID: "caustic_cloud_burn",
		FinalDamagePT:   9,
		Crit: combat.CritConfig{
			Chance:         0.25,
			Multiplier:     2.0,
			DotsCanCrit:    false,
			HealingCanCrit: true,
		},
	}

	return created, params
}

// TestRefreshDoTFields_WritesAllMutableFields pins the full field-write contract of refreshDoTFields
// so a future edit that drops one of the refreshed fields (the original bug was a dropped
// TickInterval write) fails loudly.
func TestRefreshDoTFields_WritesAllMutableFields(t *testing.T) {
	t.Parallel()

	existing, params := refreshDotFieldsCase(t)
	created := existing

	require.NotEqual(t, combat.SecondsToTicks(params.TickInterval), existing.TickInterval,
		"fixture must start with a cadence that differs from the refresh interval")

	combat.RefreshDoTFields(&existing, params)

	require.Equal(t, combat.SecondsToTicks(params.Duration), existing.DurationTicks)
	require.InDelta(t, params.Duration, existing.DurationSec, 1e-6)
	require.Equal(t, params.FinalDamagePT, existing.DamagePerTick)
	require.Equal(t, combat.SecondsToTicks(params.TickInterval), existing.TickInterval)
	require.Equal(t, combat.SecondsToTicks(params.TickInterval), existing.ElapsedTickInterval)
	require.Equal(t, params.SourceAbilityID, existing.SourceAbilityID)
	require.InDelta(t, params.Crit.Chance, existing.Crit.Chance, 1e-6)
	require.InDelta(t, params.Crit.Multiplier, existing.Crit.Multiplier, 1e-6)
	require.Equal(t, params.Crit.DotsCanCrit, existing.Crit.DotsCanCrit)
	require.Equal(t, params.Crit.HealingCanCrit, existing.Crit.HealingCanCrit)

	// What a refresh leaves alone: the DoT stays its first caster's, on its target, under its tag.
	require.Equal(t, created.Source, existing.Source)
	require.Equal(t, created.Target, existing.Target)
	require.Equal(t, created.Kit, existing.Kit)
	require.Equal(t, created.Tag, existing.Tag)
}

// A DoT refreshed with a different tick interval deals its damage on the new interval for the whole
// refreshed lifetime. Each case applies a 0.5s-interval DoT through ApplyDotHookSystem, re-applies
// it one tick later with the interval a DoTTickRate wildcard would have folded in, and counts the
// damage ticks the real DoTTickSystem emits from the refresh until the DoT expires.
//
// The server runs 20 ticks a second, so the refreshed 2s DoT lives 40 ticks: the 40th expires it
// without damage. A refresh fires on its own tick and then once per interval.
func TestRefreshedDoTTicksOnTheNewCadence(t *testing.T) {
	tests := []struct {
		name              string
		refreshedInterval float32 // seconds
		wantDamageTicks   int
	}{
		{
			// Legendary DoTTickRate 0.75: 0.375s is 7 ticks, firing on ticks 1, 8, 15, 22, 29, 36.
			name: "legendary tick rate", refreshedInterval: 0.375, wantDamageTicks: 6,
		},
		{
			// Epic DoTTickRate 0.85: 0.425s is 8 ticks, firing on ticks 1, 9, 17, 25, 33.
			name: "epic tick rate", refreshedInterval: 0.425, wantDamageTicks: 5,
		},
		{
			// No wildcard: still 10 ticks, firing on ticks 1, 11, 21, 31.
			name: "unchanged interval", refreshedInterval: 0.5, wantDamageTicks: 4,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			w := newDoTTickChainWorld(t)
			target := seedDoTTargetEnemy(w)
			casterA := spawnCaster(w)
			// Crit chance 0 keeps the damage pipeline free of rolls.
			spec := crossCasterDotSpec{damagePerTick: 3, duration: 2, tickInterval: 0.5, abilityID: "caustic_cloud"}

			emitApplyDoT(w, target, casterA, spec)
			w.Tick()
			require.Len(t, targetDoTIDs(t, w, target), 1)

			spec.tickInterval = test.refreshedInterval
			emitApplyDoT(w, target, casterA, spec)

			// The refresh lands at the end of this tick, after DoTTickSystem fired the DoT as first
			// applied. The refreshed DoT's ticks are counted from the next one.
			w.Tick()

			const lifetimeTicks = 40

			damageTicks, expiredOnTick := 0, 0
			for tick := 1; tick <= lifetimeTicks && expiredOnTick == 0; tick++ {
				damage, removed := tickAndCollect(t, w)
				damageTicks += len(damage)

				if tick == 1 {
					require.Len(t, targetDoTIDs(t, w, target), 1, "the re-apply refreshes the DoT in place")
				}

				if len(removed) > 0 {
					expiredOnTick = tick
				}
			}

			require.Equal(t, lifetimeTicks, expiredOnTick, "the refreshed DoT lives its full new duration")
			require.Equal(t, test.wantDamageTicks, damageTicks)
		})
	}
}
