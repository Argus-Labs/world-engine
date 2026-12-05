package combat_test

// Ported from Rampage's shards/gameplay/internal/abilities/systems/apply_buff_refresh_e2e_test.go.
//
// Rampage drives applyBuffWithDurationAwareMerge from a one-off system. Here the refresh arrives as
// the apply_buff hook that calls the same merge, through a whole tick.

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/pkg/next/cardinal/cardinaltest"
	"github.com/argus-labs/world-engine/pkg/next/examples/rampage/combat"
)

// TestSelfHasteRefreshRemovalBroadcastsSpeedBoostStatusKind: an existing positive movement_speed
// buff (self_haste_v1, modifier=+0.3, 5s) is refreshed with a longer duration (10s) and a new tag
// (self_haste_v2). The merge finds the matching entry (same BuffType + ModifierAmount),
// existingRemaining(5) < newRemaining(10), so it refreshes the entry in place and, because the old
// tag differs from the new, broadcasts StatusEffectRemoved for the OLD tag.
//
// The StatusKind on that wire event must be "speed_boost" — the canonical
// DeriveStatusKindFromBuffType value the apply path emits on StatusEffectApplied — not the raw
// "movement_speed" buffType string. This test pins the refresh-removal path to the same canonical
// StatusKind as expiry and despawn.
func TestSelfHasteRefreshRemovalBroadcastsSpeedBoostStatusKind(t *testing.T) {
	w := newCombatWorld(t, combat.Config{})
	target := spawnPlayer(w, w.Player("target"), "Target", 100)

	// Seed the existing buff v1 on its own entity, naming the target it modifies. It has 5s
	// remaining at tick 0.
	w.SpawnChild(target, combat.Buff{
		BuffType:       combat.BuffTypeMovementSpeed,
		ModifierAmount: 0.3,
		DurationSec:    5,
		ExpiresAtTick:  combat.BuffLifetimeTicks(5),
		Tag:            "self_haste_v1",
		Target:         target,
	})

	// Refresh with the same BuffType + ModifierAmount but a new Tag and a longer duration, so the
	// merge refreshes in place and the refresh-removal branch fires (old tag != new tag).
	sendHook(w, combat.HookContext{
		Caster: target,
		Target: target,
		Spec: combat.HookSpec{
			Kind:           combat.HookApplyBuff,
			BuffType:       combat.BuffTypeMovementSpeed,
			ModifierAmount: 0.3,
			DurationSec:    10, // longer than existing (5) → existingRemaining < newRemaining
			Tag:            "self_haste_v2",
		},
	})
	w.Tick()

	removed := cardinaltest.Events[combat.StatusEffectRemoved](w)
	require.Len(t, removed, 1, "exactly one refresh-removal broadcast")
	require.Equal(t, "self_haste_v1", removed[0].EffectID,
		"the OLD tag (v1) is broadcast on refresh-removal, not v2")
	require.Equal(t, combat.StatusKindSpeedBoost, removed[0].StatusKind,
		"StatusKind == 'speed_boost' for refresh-removal (was 'movement_speed' from the pre-fix divergent copy)")
	require.Equal(t, "speed_boost", removed[0].StatusKind,
		"StatusKind literal value matches canonical wire string")

	// The entry was refreshed in place: still one buff, now v2.
	buffs := buffsOn(w, target)
	require.Len(t, buffs, 1)
	require.Equal(t, "self_haste_v2", buffs[0].Value.Tag)
}
