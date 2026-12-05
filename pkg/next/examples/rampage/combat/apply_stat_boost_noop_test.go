package combat_test

// Ported from Rampage's shards/gameplay/internal/abilities/systems/apply_stat_boost_noop_test.go.
//
// The applyBuff hooks go in at the hook executor. Rampage names its casters by IDs (10, 20) that
// belong to no entity; here they are spawned, and the tag of a stacking buff, which ends in its
// caster's ID, is built from the entity.
//
// A tick of Rampage's TestWorld moves the buff clock a whole second; here a second is 20 ticks, so
// where a test leans on that second between two applications the second hook is sent 20 ticks
// after the first. A buff here carries the tick it expires at instead of the millisecond it
// started at: its start is that tick less its lifetime.

import (
	"fmt"
	"math"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/pkg/next/cardinal"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/cardinaltest"
	"github.com/argus-labs/world-engine/pkg/next/examples/rampage/combat"
)

// The pure helpers behind the applyBuff merge (remainingDurationSeconds, shouldRefreshMatchingBuff)
// are tested directly. The merge itself is tested through ApplyStatBoostHookSystem: applyBuff hooks
// go in, and the target's buff entities and the StatusEffectApplied broadcast come out.

// emitApplyBuff queues one applyBuff hook from caster onto target for the next tick.
func emitApplyBuff(
	w *cardinaltest.World, caster, target cardinal.Entity, buffType string, amount, duration float32, tag string,
) {
	sendHook(w, combat.HookContext{
		Caster: caster,
		Target: target,
		Spec: combat.HookSpec{
			Kind:           combat.HookApplyBuff,
			BuffType:       buffType,
			ModifierAmount: amount,
			DurationSec:    duration,
			Tag:            tag,
		},
	})
}

// appliedEffectIDs lists the effects the last tick announced to clients as applied.
func appliedEffectIDs(w *cardinaltest.World) []string {
	var ids []string
	for _, sent := range cardinaltest.Events[combat.StatusEffectApplied](w) {
		ids = append(ids, sent.EffectID)
	}

	return ids
}

// waitBuffSecond runs the ticks that leave the next tick one second of buff time after the last.
func waitBuffSecond(w *cardinaltest.World) {
	w.TickN(combat.ServerTickRateHz - 1)
}

// buffStartTick is the tick a timed buff started on: the tick it expires at less its lifetime.
func buffStartTick(buff combat.Buff) cardinal.TickNum {
	return buff.ExpiresAtTick - combat.BuffLifetimeTicks(buff.DurationSec)
}

// TestShouldRefreshMatchingBuff pins the duration-aware re-apply policy that the stun hook models
// with decideStunReapply. When the existing entry outlives or equals the incoming one the
// re-apply is a no-op (false); only when the incoming one strictly outlives the existing one does it
// refresh (true). The +Inf/+Inf case (overlapping infinite-duration zones) is the production
// trigger and must land on the no-op side so emission is suppressed.
func TestShouldRefreshMatchingBuff(t *testing.T) {
	t.Parallel()

	inf := math.Inf(1)

	tests := []struct {
		name              string
		existingRemaining float64
		newRemaining      float64
		wantRefresh       bool
	}{
		{name: "incoming strictly outlasts existing refreshes",
			existingRemaining: 1.0, newRemaining: 3.0, wantRefresh: true},
		{name: "existing strictly outlasts incoming is no-op",
			existingRemaining: 5.0, newRemaining: 2.0, wantRefresh: false},
		{name: "equal finite remaining is no-op",
			existingRemaining: 2.0, newRemaining: 2.0, wantRefresh: false},
		{name: "both infinite is no-op (wyvern slow zones)",
			existingRemaining: inf, newRemaining: inf, wantRefresh: false},
		{name: "existing infinite outlasts finite incoming is no-op",
			existingRemaining: inf, newRemaining: 5.0, wantRefresh: false},
		{name: "existing expired refreshes against live incoming",
			existingRemaining: 0.0, newRemaining: 2.0, wantRefresh: true},
		{name: "incoming already expired is no-op against live existing",
			existingRemaining: 2.0, newRemaining: 0.0, wantRefresh: false},
		{name: "both expired is no-op (equal at zero)",
			existingRemaining: 0.0, newRemaining: 0.0, wantRefresh: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got := combat.ShouldRefreshMatchingBuff(tt.existingRemaining, tt.newRemaining)
			require.Equal(t, tt.wantRefresh, got)
		})
	}
}

// Re-applying a buff that would run out sooner than the one already on the target changes nothing
// and announces nothing. The second slow arrives a second after the first, so the 5s slow has 4s
// left when the 2s one arrives.
func TestApplyBuffShorterReapplyIsNoOp(t *testing.T) {
	w, target := newInflictStatusEffectWorld(t)
	caster := spawnCaster(w)

	emitApplyBuff(w, caster, target, combat.BuffTypeMovementSpeed, -0.3, 5, "snowball_slow")
	w.Tick()
	require.Equal(t, []string{"snowball_slow"}, appliedEffectIDs(w))

	first := buffsOnTarget(w, target)
	require.Len(t, first, 1)
	require.InDelta(t, float32(5), first[0].DurationSec, 1e-6)

	waitBuffSecond(w)
	emitApplyBuff(w, caster, target, combat.BuffTypeMovementSpeed, -0.3, 2, "snowball_slow")
	w.Tick()

	require.Equal(t, first, buffsOnTarget(w, target), "the longer-lived slow must be kept unchanged")
	require.Empty(t, appliedEffectIDs(w), "a re-apply that changes nothing must not be announced")
	require.Empty(t, cardinaltest.Events[combat.SpeedBoostApplied](w))
}

// Buffs only merge within one buff type: a damage debuff of the same size as a slow already on the
// target is added next to it and announced.
func TestApplyBuffDifferentTypeAddsSecondBuff(t *testing.T) {
	w, target := newInflictStatusEffectWorld(t)
	caster := spawnCaster(w)

	emitApplyBuff(w, caster, target, combat.BuffTypeMovementSpeed, -0.25, -1, "move_slow")
	w.Tick()
	emitApplyBuff(w, caster, target, combat.BuffTypeDamage, -0.25, -1, "dmg_debuff")
	w.Tick()

	require.Equal(t, []string{"dmg_debuff"}, appliedEffectIDs(w))

	buffs := map[string]string{}
	for _, buff := range buffsOnTarget(w, target) {
		buffs[buff.Tag] = buff.BuffType
	}

	require.Equal(t, map[string]string{
		"move_slow":  combat.BuffTypeMovementSpeed,
		"dmg_debuff": combat.BuffTypeDamage,
	}, buffs)
}

// A stacking_damage buff keeps one entry per source: a second caster applying the same buff adds
// its own entry, tagged with its entity ID, instead of merging into the first caster's.
func TestApplyBuffStackingDamageFromAnotherSourceAddsSecondBuff(t *testing.T) {
	w, target := newInflictStatusEffectWorld(t)
	first, second := spawnCaster(w), spawnCaster(w)
	firstTag := fmt.Sprintf("slam_buff_%d", uint64(first))
	secondTag := fmt.Sprintf("slam_buff_%d", uint64(second))

	emitApplyBuff(w, first, target, combat.BuffTypeStackingDamage, 0.2, 5, "slam_buff")
	w.Tick()
	emitApplyBuff(w, second, target, combat.BuffTypeStackingDamage, 0.2, 5, "slam_buff")
	w.Tick()

	require.Equal(t, []string{secondTag}, appliedEffectIDs(w))

	sources := map[string]cardinal.Entity{}
	for _, buff := range buffsOnTarget(w, target) {
		sources[buff.Tag] = buff.Source
	}

	require.Equal(t, map[string]cardinal.Entity{firstTag: first, secondTag: second}, sources)
}

// The same source re-applying its stacking_damage buff with more time left refreshes its one
// entry: the duration and start time move to the new application, and the refresh is announced.
func TestApplyBuffStackingDamageFromSameSourceRefreshes(t *testing.T) {
	w, target := newInflictStatusEffectWorld(t)
	caster := spawnCaster(w)

	emitApplyBuff(w, caster, target, combat.BuffTypeStackingDamage, 0.2, 2, "slam_buff")
	w.Tick()

	first := buffsOnTarget(w, target)
	require.Len(t, first, 1)

	waitBuffSecond(w)
	emitApplyBuff(w, caster, target, combat.BuffTypeStackingDamage, 0.2, 5, "slam_buff")
	w.Tick()

	require.Equal(t, []string{fmt.Sprintf("slam_buff_%d", uint64(caster))}, appliedEffectIDs(w))

	buffs := buffsOnTarget(w, target)
	require.Len(t, buffs, 1, "one source keeps one entry")
	require.InDelta(t, float32(5), buffs[0].DurationSec, 1e-6)
	// The second application lands a second after the first: 20 ticks of 50 ms.
	require.Equal(t, buffStartTick(first[0])+combat.ServerTickRateHz, buffStartTick(buffs[0]))
}
