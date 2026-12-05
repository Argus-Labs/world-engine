package combat_test

// Ported from Rampage's shards/gameplay/internal/abilities/systems/movespeed_drop_test.go.
//
// Rampage's dispatcher routes a hook by a dispatch name, a string that MapHookTypeToHookName makes
// of the authored hook type, and returns an error for a name it does not know. Here a hook carries
// a typed HookKind, HookKind.dispatched is the dispatch table, and the hook executor drops a kind
// outside it without an error value, so the drop is observed through a tick: nothing is dispatched
// and nothing lands on the target.
//
// The hooks of snowball and ice_blast are read from testdata/shipped_hooks.json, which holds all
// six of them. The port runs four of the six; spawnProjectile and spawnAoE belong to systems
// outside combat, and the executor passes them on under Rampage's dispatch names, so the dispatch
// guard covers all six. TestShippedAbilitiesAllDispatch, which runs that guard over the whole
// catalog through MapHookTypeToHookName, is not ported (see testdata/manifest.tsv).

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/pkg/next/cardinal/cardinaltest"
	"github.com/argus-labs/world-engine/pkg/next/examples/rampage/combat"
)

// The movementSpeedBoost family has no constant: these are the authored and dispatch spellings the
// snowball/ice_blast slow shipped with before it was migrated to applyBuff.
const (
	deadMoveSpeedBoostHookType     = "movementSpeedBoost"
	deadMoveSpeedBoostDispatchName = "movementSpeedBoost_hook"
)

// shippedAbilityHooks returns the hooks testdata/shipped_hooks.json holds of one shipped ability,
// as authored, by selector. Unlike shippedSpec it does not translate them, so it also returns a
// hook of a type the port does not run.
func shippedAbilityHooks(t *testing.T, abilityID string) map[string]shippedHook {
	t.Helper()

	all := map[string]shippedHook{}
	require.NoError(t, json.Unmarshal(shippedHooksJSON, &all), "unmarshal shipped hooks")

	hooks := map[string]shippedHook{}

	for selector, hook := range all {
		if strings.HasPrefix(selector, "abilities.json:"+abilityID+"/") {
			hooks[selector] = hook
		}
	}

	return hooks
}

// TestMovementSpeedBoostHookIsDroppedByDispatcher pins the dispatcher contract for the dead
// "movementSpeedBoost" name: neither the bare hookType (the form snowball/ice_blast authored) nor
// the "movementSpeedBoost_hook" dispatch name Rampage makes of it is a kind the dispatcher routes,
// so HookExecutorSystem drops such a hook on every hit.
//
// The fix migrates the data to applyBuff rather than restoring this case (the name is ambiguous —
// a self-haste and a slow share it). This test turns the silent "someone re-added the case"
// regression into a loud one: a maintainer who adds either name to the dispatched kinds will see
// this test flip from green to red.
func TestMovementSpeedBoostHookIsDroppedByDispatcher(t *testing.T) {
	t.Parallel()

	// The slow as snowball shipped it under the dead name.
	slow := combat.HookSpec{
		BuffType:       combat.BuffTypeMovementSpeed,
		ModifierAmount: -0.35,
		DurationSec:    1.5,
		Tag:            "snowball_slow_tag",
	}

	for _, dead := range []combat.HookKind{deadMoveSpeedBoostHookType, deadMoveSpeedBoostDispatchName} {
		require.False(t, combat.IsDispatchableHookKind(dead))

		w := newCombatWorld(t, combat.Config{})
		caster := spawnPlayer(w, w.Player("caster"), "Caster", 100)
		target := spawnEnemy(w, "slime", 100, combat.Position{})

		slow.Kind = dead
		sendHook(w, combat.HookContext{Caster: caster, Target: target, AbilityID: "snowball", Spec: slow})
		w.Tick()

		require.Empty(t, cardinaltest.Signals[combat.DispatchedHookSignal](w), "the hook must be dropped")
		require.Empty(t, buffsOnTarget(w, target), "a dropped slow slows nothing")

		// The same hook under the kind the data was migrated to is routed, and slows.
		slow.Kind = combat.HookApplyBuff
		sendHook(w, combat.HookContext{Caster: caster, Target: target, AbilityID: "snowball", Spec: slow})
		w.Tick()

		require.Len(t, cardinaltest.Signals[combat.DispatchedHookSignal](w), 1)
		require.Len(t, buffsOnTarget(w, target), 1)
	}
}

// TestShippedSnowballAndIceBlastSlowMigratedToApplyBuff pins the data fix: snowball and ice_blast
// no longer author the dead "movementSpeedBoost" hookType; their slow routes through applyBuff
// with buffType "movement_speed" (the path wyvern_slow_zones / wyrm_flame_web_eruption et al.
// were migrated to), and each ability passes the dispatch guardrail.
func TestShippedSnowballAndIceBlastSlowMigratedToApplyBuff(t *testing.T) {
	t.Parallel()

	// Rampage's dispatcher routes every hook the two abilities author. The port has the systems of
	// four of the six; these two hook types belong to systems it does not have, and are passed on
	// under the name Rampage dispatches them by.
	outsideCombat := map[string]combat.HookKind{
		"spawnProjectile": combat.HookSpawnProjectile,
		"spawnAoE":        combat.HookSpawnAoE,
	}

	for _, id := range []string{"snowball", "ice_blast"} {
		hooks := shippedAbilityHooks(t, id)
		require.Len(t, hooks, 3, "testdata must hold every hook %q authors", id)

		require.False(t, abilityHasHookType(hooks, deadMoveSpeedBoostHookType),
			"%q still ships the dead %q hookType", id, deadMoveSpeedBoostHookType)
		require.False(t, abilityHasHookType(hooks, "applyMovementSpeedBoost"),
			"%q ships the dead applyMovementSpeedBoost hookType", id)

		slows := abilityApplyBuffMovementSpeedSlows(t, hooks)
		require.Len(t, slows, 1,
			"%q slow is not an applyBuff movement_speed slow (missing buffType or non-negative modifier)", id)

		// The dispatch guardrail.
		for selector, hook := range hooks {
			kind, runs := shippedHookKind(hook.HookType)
			if !runs {
				require.Contains(t, outsideCombat, hook.HookType,
					"%s authors a hook type nothing accounts for", selector)

				kind = outsideCombat[hook.HookType]
			}

			require.True(t, combat.IsDispatchableHookKind(kind),
				"%s authors an unroutable hook after migration", selector)
		}

		// And the slow does what the migration was for: sent through the hook executor it is
		// dispatched and slows its target.
		w := newCombatWorld(t, combat.Config{})
		caster := spawnPlayer(w, w.Player("caster"), "Caster", 100)
		target := spawnEnemy(w, "slime", 100, combat.Position{})

		sendHook(w, combat.HookContext{Caster: caster, Target: target, AbilityID: id, Spec: slows[0]})
		w.Tick()

		landed := buffsOnTarget(w, target)
		require.Len(t, landed, 1, "%q slow must land", id)
		require.Equal(t, combat.BuffTypeMovementSpeed, landed[0].BuffType)
		require.Negative(t, landed[0].ModifierAmount)
	}
}

// abilityHasHookType reports whether any hook on any trigger of the ability authors the given
// hookType string verbatim.
func abilityHasHookType(hooks map[string]shippedHook, hookType string) bool {
	for _, hook := range hooks {
		if hook.HookType == hookType {
			return true
		}
	}

	return false
}

// abilityApplyBuffMovementSpeedSlows returns the hooks of the ability that are an applyBuff
// movement-speed slow: hookType "applyBuff", buffType "movement_speed", and a negative
// modifierAmount. A positive modifierAmount is a self-haste (also routed via applyBuff), so the
// sign check is what distinguishes the migrated slow.
func abilityApplyBuffMovementSpeedSlows(t *testing.T, hooks map[string]shippedHook) []combat.HookSpec {
	t.Helper()

	var slows []combat.HookSpec

	for selector, hook := range hooks {
		if kind, _ := shippedHookKind(hook.HookType); kind != combat.HookApplyBuff {
			continue
		}

		spec := shippedSpec(t, selector)
		if spec.BuffType != combat.BuffTypeMovementSpeed {
			continue
		}

		if spec.ModifierAmount < 0 {
			slows = append(slows, spec)
		}
	}

	return slows
}
