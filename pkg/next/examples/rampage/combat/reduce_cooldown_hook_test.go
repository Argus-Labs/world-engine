package combat_test

// Ported from Rampage's shards/gameplay/internal/abilities/systems/reduce_cooldown_hook_test.go.
//
// The reduceCooldown hook itself (reduce_cooldown_hook.go) is not ported, so the three tests of
// what it does to a cooldown are not here. What is ported is on either side of it:
//
//   - the gates in front of every hook, read off whether HookExecutorSystem dispatched the hook
//     (see activation_gates_test.go) instead of off the cut a reduceCooldown would have made;
//   - AbilityCooldownSystem's step that tells the client about a cut. Rampage's tests run that step
//     alone, as a system of their own; here it is the function SendCooldownReduced, called on a
//     runtime that was cut by hand the way reduceCooldown cuts it. Each test also runs the whole
//     AbilityCooldownSystem, where the pass spends its own tick of cooldown before it reports.

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/pkg/next/cardinal"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/cardinaltest"
	"github.com/argus-labs/world-engine/pkg/next/examples/rampage/combat"
)

const (
	cooldownTestAbility = "seeker_missile"
	cooldownTestStart   = float32(4)
)

// Values of the aoeZone hook parameter, as the shipped data authors them.
const (
	aoeZoneCore = "core"
	aoeZoneRim  = "rim"
)

// The gates sit in front of every hook, so a gated-out hook must not run.
func TestHookGatesSkipAReduceCooldownThatDoesNotMatch(t *testing.T) {
	// The test context carries no AoE hit, so its trigger type is empty and its hit counts as core.
	require.False(t, runGatedHook(t, gatedHit{}, func(s *combat.HookSpec) {
		s.OnlyTriggerType = combat.TriggerOnHit
	}), "onlyTriggerType must skip a hook whose trigger differs")
	require.False(t, runGatedHook(t, gatedHit{}, func(s *combat.HookSpec) {
		s.AoEZone = aoeZoneRim
	}), "aoeZone rim must skip a full-strength hit")
	require.True(t, runGatedHook(t, gatedHit{}, func(s *combat.HookSpec) {
		s.AoEZone = aoeZoneCore
	}), "aoeZone core must let a full-strength hit through")
}

// cutCooldown shortens a cooldown by fraction of what remains and marks the cut as not yet sent to
// the client: what one reduceCooldown hook does to the caster's ability.
func cutCooldown(runtime *combat.AbilityRuntime, fraction float32) {
	runtime.CooldownRemaining -= runtime.CooldownRemaining * fraction
	runtime.CooldownReducedUnsent = true
}

// spawnCoolingAbility spawns a caster and its ability with the given runtime.
func spawnCoolingAbility(w *cardinaltest.World, runtime combat.AbilityRuntime) (cardinal.Entity, cardinal.Entity) {
	caster := spawnPlayer(w, w.Player("caster"), "Caster", 100)

	return caster, spawnAbility(w, caster, combat.AbilityKit{AbilityID: cooldownTestAbility}, runtime)
}

// The client counts a cooldown down on its own, so cuts must reach it: as one event per tick carrying
// the remaining time, however many enemies cut it.
func TestReduceCooldownTellsTheClientOncePerTick(t *testing.T) {
	w := newCombatWorld(t, combat.Config{})
	caster, ability := spawnCoolingAbility(w, combat.AbilityRuntime{
		CooldownStarted: true, CooldownRemaining: cooldownTestStart,
	})

	// Two enemies cut the cooldown by a quarter each in one tick.
	cut := mustGet[combat.AbilityRuntime](t, w, ability)
	for range 2 {
		cutCooldown(&cut, 0.25)
	}

	// The send step alone, as Rampage's test runs it.
	runtime := cut

	sent, ok := combat.SendCooldownReduced(&runtime, cooldownTestAbility)
	require.True(t, ok, "two cuts in one tick reach the client as one event")
	require.Equal(t, caster, sent.Owner)
	require.Equal(t, cooldownTestAbility, sent.AbilityID)
	require.InDelta(t, cooldownTestStart*0.75*0.75, sent.CooldownRemaining, 1e-5)
	require.False(t, runtime.CooldownReducedUnsent)

	_, again := combat.SendCooldownReduced(&runtime, cooldownTestAbility)
	require.False(t, again, "a cut is sent once")

	// The same through the whole cooldown pass, which first spends its own tick of the cooldown.
	cardinaltest.Set(w, ability, cut)
	cardinaltest.RunSystem[combat.AbilityCooldownSystem](w)

	events := cardinaltest.Events[combat.AbilityCooldownReduced](w)
	require.Len(t, events, 1, "two cuts in one tick reach the client as one event")
	require.Equal(t, caster, events[0].Owner)
	require.Equal(t, cooldownTestAbility, events[0].AbilityID)
	require.InDelta(t, cooldownTestStart*0.75*0.75-1.0/combat.ServerTickRateHz, events[0].CooldownRemaining, 1e-5)
	require.False(t, mustGet[combat.AbilityRuntime](t, w, ability).CooldownReducedUnsent)

	// Events reports the latest tick only, so this pass sending nothing means the cut went out once.
	cardinaltest.RunSystem[combat.AbilityCooldownSystem](w)
	require.Empty(t, cardinaltest.Events[combat.AbilityCooldownReduced](w), "a cut is sent once")
}

// A cooldown that ran out before the cut was sent needs no event; finishing it already tells the client.
func TestFinishedCooldownSendsNoCut(t *testing.T) {
	w := newCombatWorld(t, combat.Config{})
	caster, ability := spawnCoolingAbility(w, combat.AbilityRuntime{CooldownReducedUnsent: true})

	// The send step alone, on a cooldown with nothing left.
	runtime := mustGet[combat.AbilityRuntime](t, w, ability)
	require.Equal(t, caster, runtime.OwnerEntity)

	_, ok := combat.SendCooldownReduced(&runtime, cooldownTestAbility)
	require.False(t, ok)
	require.False(t, runtime.CooldownReducedUnsent)

	// Through the whole cooldown pass: a cooldown that was cut and runs out in this pass is finished,
	// not reported as cut.
	cardinaltest.Set(w, ability, combat.AbilityRuntime{
		OwnerEntity: caster, CooldownStarted: true, CooldownRemaining: 0.04, CooldownReducedUnsent: true,
	})
	cardinaltest.RunSystem[combat.AbilityCooldownSystem](w)

	require.Empty(t, cardinaltest.Events[combat.AbilityCooldownReduced](w))
	require.False(t, mustGet[combat.AbilityRuntime](t, w, ability).CooldownReducedUnsent)
	require.Len(t, cardinaltest.Events[combat.ActiveAbilityCooldownFinished](w), 1,
		"finishing the cooldown tells the client")
}
