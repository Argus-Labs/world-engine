package combat_test

// Ported from Rampage's shards/gameplay/internal/abilities/systems/remove_status_effect_hook_system_test.go.
//
// The shipped hooks are read from testdata/shipped_hooks.json, each by the selector of the first
// hook of its type on its trigger, which is the one Rampage's shippedHook picks. They go in at the
// hook executor instead of straight to their handler. A buff the hook leaves without a duration
// lasts forever, which a HookSpec says with DurationSec -1.

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/pkg/next/cardinal"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/cardinaltest"
	"github.com/argus-labs/world-engine/pkg/next/examples/rampage/combat"
)

// The selectors of the shipped hooks these tests read.
const (
	wyvernSlowSelector      = "abilities.json:wyvern_slow_zones/OnAoEEnter/0"
	wyvernExitSelector      = "abilities.json:wyvern_slow_zones/OnAoEExit/0"
	auraHealCleanseSelector = "abilities.json:aura_heal/OnAoEEnter/1"
	freezeRaySlowSelector   = "abilities.json:troll_warden_freeze_ray/OnAoETick/0"
	freezeRayExitSelector   = "abilities.json:troll_warden_freeze_ray/OnAoEExit/0"
)

// The Wyvern's slow zone tags its slow with an authored tag, not a status_slowed_ one. Both shipped
// removals must clear it: Healing Aura's cleanse by kind and the zone's own exit by effect ID.
func TestRemoveStatusEffectClearsShippedWyvernSlow(t *testing.T) {
	wyvernSlow := shippedHookOfKind(t, wyvernSlowSelector, combat.HookApplyBuff)

	removals := []struct {
		name    string
		removal combat.HookSpec
	}{
		{"aura_heal cleanse by kind",
			shippedHookOfKind(t, auraHealCleanseSelector, combat.HookRemoveStatus)},
		{"wyvern_slow_zones exit by effect ID",
			shippedHookOfKind(t, wyvernExitSelector, combat.HookRemoveStatus)},
	}
	for _, tc := range removals {
		t.Run(tc.name, func(t *testing.T) {
			w, target := newInflictStatusEffectWorld(t)

			emitHook(w, target, wyvernSlow)
			w.Tick()

			slows := buffsOnTarget(w, target)
			require.Len(t, slows, 1, "the wyvern slow must be applied before the removal")
			require.InDelta(t, float32(-0.25), slows[0].ModifierAmount, 1e-6)

			emitHook(w, target, tc.removal)
			w.Tick()

			require.Empty(t, buffsOnTarget(w, target), "the slow buff must be destroyed")
			require.True(t, w.Alive(target))

			// An entity with no buff left has no BuffList row: every sum is zero.
			sums, _ := cardinaltest.Get[combat.BuffList](w, target)
			require.Zero(t, sums.MovementSpeedModifierSum,
				"the target must move at full speed again")

			removed := cardinaltest.Events[combat.StatusEffectRemoved](w)
			require.Len(t, removed, 1)
			require.Equal(t, slows[0].Tag, removed[0].EffectID,
				"the client clears the icon it tracked under the applied tag")
			require.Equal(t, combat.StatusKindSlowed, removed[0].StatusKind)
		})
	}
}

// A removal spares what it does not target: Healing Aura's cleanse keeps a speed boost, and the
// freeze ray's exit removes only its own slow, not a Wyvern slow the player is still standing in.
func TestRemoveStatusEffectSparesUntargetedBuffs(t *testing.T) {
	haste := combat.HookSpec{
		Kind:           combat.HookApplyBuff,
		BuffType:       combat.BuffTypeMovementSpeed,
		ModifierAmount: 0.2,
		DurationSec:    -1, // no duration authored: forever
		Tag:            "test_haste_tag",
	}

	wyvernSlow := shippedHookOfKind(t, wyvernSlowSelector, combat.HookApplyBuff)

	cases := []struct {
		name                     string
		removed, spared, removal combat.HookSpec
	}{
		{
			name:    "aura_heal cleanse spares a speed boost",
			removed: wyvernSlow,
			spared:  haste,
			removal: shippedHookOfKind(t, auraHealCleanseSelector, combat.HookRemoveStatus),
		},
		{
			name:    "troll_warden_freeze_ray exit spares the wyvern slow",
			removed: shippedHookOfKind(t, freezeRaySlowSelector, combat.HookApplyBuff),
			spared:  wyvernSlow,
			removal: shippedHookOfKind(t, freezeRayExitSelector, combat.HookRemoveStatus),
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w, target := newInflictStatusEffectWorld(t)

			emitHook(w, target, tc.removed)
			emitHook(w, target, tc.spared)
			w.Tick()
			require.Len(t, buffsOnTarget(w, target), 2, "both buffs must be applied before the removal")

			emitHook(w, target, tc.removal)
			w.Tick()

			kept := buffsOnTarget(w, target)
			require.Len(t, kept, 1)
			require.Equal(t, tc.spared.Tag, kept[0].Tag)

			removed := cardinaltest.Events[combat.StatusEffectRemoved](w)
			require.Len(t, removed, 1)
			require.Equal(t, tc.removed.Tag, removed[0].EffectID)
		})
	}
}

// shippedHookOfKind returns the shipped hook under selector, which must be a hook of kind: the
// first hook of that type its ability authors on that trigger.
func shippedHookOfKind(t *testing.T, selector string, kind combat.HookKind) combat.HookSpec {
	t.Helper()

	spec := shippedSpec(t, selector)
	if spec.Kind != kind {
		t.Fatalf("shipped hook %s is a %s hook, want %s", selector, spec.Kind, kind)
	}

	return spec
}

func emitHook(w *cardinaltest.World, target cardinal.Entity, spec combat.HookSpec) {
	sendHook(w, combat.HookContext{Target: target, Spec: spec})
}
