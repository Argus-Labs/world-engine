package combat_test

// Ported from Rampage's shards/gameplay/internal/abilities/systems/remove_dot_cross_caster_test.go.
//
// The two aura_heal hooks are read from testdata/shipped_hooks.json. Rampage's world for this test
// registers the apply and removal systems and hands each hook straight to its handler; so does the
// port, which sends the hook as the DispatchedHookSignal the executor would have sent and runs the
// handler alone (runAuraHook). Rampage names the aura owners by IDs that belong to no entity; here
// they are spawned.

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/pkg/next/cardinal"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/cardinaltest"
	"github.com/argus-labs/world-engine/pkg/next/examples/rampage/combat"
)

// The shipped aura_heal stacks one aura_heal_effect heal per aura on enter and removes that tag on
// exit, so a player standing in two healers' auras carries two same-tag heals, one per owner.
// Leaving an aura must end the heal its owner applied and leave every other owner's running.

func TestAuraExitRemovesOnlyTheLeavingOwnersHeal(t *testing.T) {
	enter, exit := shippedAuraHealHooks(t)

	// The owners are named by their place in the list each case spawns.
	const casterA, casterB, casterC = 0, 1, 2

	cases := []struct {
		name   string
		enters []int // the owners of the auras the target walks into, in order
		exit   int   // the owner of the aura it leaves
		want   []int // the owners whose heals still run
	}{
		{name: "the only aura", enters: []int{casterA}, exit: casterA},
		{
			name:   "the first of two overlapping auras",
			enters: []int{casterA, casterB}, exit: casterA, want: []int{casterB},
		},
		{
			name:   "the second of two overlapping auras",
			enters: []int{casterA, casterB}, exit: casterB, want: []int{casterA},
		},
		{
			// Its own heal already ended (expired or cleansed), so it has nothing left to remove.
			name:   "an aura whose heal is already gone",
			enters: []int{casterA, casterB}, exit: casterC, want: []int{casterA, casterB},
		},
		{
			// One owner's overlapping zones each stacked a heal; leaving one zone ends one heal.
			name:   "one of an owner's two overlapping zones",
			enters: []int{casterA, casterA}, exit: casterA, want: []int{casterA},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w := newRemoveDoTWorld(t)

			target := seedDoTTarget(w)
			owners := []cardinal.Entity{spawnCaster(w), spawnCaster(w), spawnCaster(w)}

			// ownersOf turns a case's list of owners into their entities.
			ownersOf := func(indexes []int) []cardinal.Entity {
				var out []cardinal.Entity
				for _, i := range indexes {
					out = append(out, owners[i])
				}

				return out
			}

			for _, owner := range tc.enters {
				runAuraHook(w, enter, target, owners[owner])
			}

			require.Equal(t, ownersOf(tc.enters), healSources(t, w, target),
				"each aura entered stacks its owner's heal")

			runAuraHook(w, exit, target, owners[tc.exit])
			require.Equal(t, ownersOf(tc.want), healSources(t, w, target))
		})
	}
}

// newRemoveDoTWorld is the world of the apply and removal path: the test runs those systems one at
// a time, and no other.
func newRemoveDoTWorld(t *testing.T) *cardinaltest.World {
	t.Helper()

	return newCrossCasterDoTWorld(t)
}

// shippedAuraHealHooks returns aura_heal's OnAoEEnter applyDoT and OnAoEExit removeDoT hooks.
func shippedAuraHealHooks(t *testing.T) (combat.HookSpec, combat.HookSpec) {
	t.Helper()

	enter := shippedSpec(t, "abilities.json:aura_heal/OnAoEEnter/0")
	require.Equal(t, combat.HookApplyDot, enter.Kind, "aura_heal must apply its heal on enter")
	require.Negative(t, enter.Damage, "the DoT aura_heal applies is a heal")

	exit := shippedSpec(t, "abilities.json:aura_heal/OnAoEExit/0")
	require.Equal(t, combat.HookRemoveDot, exit.Kind)
	require.Equal(t, enter.Tag, exit.Tag, "the exit removes the tag the enter applied")

	return enter, exit
}

// runAuraHook fires hook as the aura owned by owner fires it on target, the zone's owner being the
// hook's caster, and runs the systems Rampage's world registers for it: ApplyDotHookSystem for the
// heal, RemoveDotHookSystem and then DotRemovalSystem, with the removals the first asked for, for
// the exit.
func runAuraHook(w *cardinaltest.World, hook combat.HookSpec, target, owner cardinal.Entity) {
	cardinaltest.SendSignal(w, combat.DispatchedHookSignal{
		Kind:    hook.Kind,
		Context: combat.HookContext{Caster: owner, Target: target, AbilityID: "aura_heal", Spec: hook},
	})

	if hook.Kind == combat.HookApplyDot {
		cardinaltest.RunSystem[combat.ApplyDotHookSystem](w)

		return
	}

	cardinaltest.RunSystem[combat.RemoveDotHookSystem](w)

	for _, removal := range cardinaltest.Signals[combat.RemoveDoTSignal](w) {
		cardinaltest.SendSignal(w, removal)
	}

	cardinaltest.RunSystem[combat.DotRemovalSystem](w)
}

// healSources lists the owner of each heal on target, in the order they were applied.
func healSources(t *testing.T, w *cardinaltest.World, target cardinal.Entity) []cardinal.Entity {
	t.Helper()

	var sources []cardinal.Entity
	for _, id := range targetDoTIDs(t, w, target) {
		sources = append(sources, loadDoT(t, w, id).Source)
	}

	return sources
}

// Not one of Rampage's tests. A removeDoT hook reads the context's target and nothing else
// (remove_dot_hook_system.go:20): it is the one handler that does not resolve a target of its own,
// so a hook that names its caster, or comes with no target, removes nothing.
func TestRemoveDotHookActsOnTheContextTargetOnly(t *testing.T) {
	w := newCombatWorld(t, combat.Config{})
	caster := spawnPlayer(w, w.Player("caster"), "Caster", 100)

	burn := combat.HookSpec{Kind: combat.HookApplyDot, Damage: 1, DurationSec: 10, TickIntervalSec: 1, Tag: "burn"}
	sendHook(w, combat.HookContext{Caster: caster, Target: caster, Spec: burn})
	w.Tick()
	require.Len(t, dotsOn(w, caster), 1, "the caster burns")

	// Neither a hook aimed at its caster nor one with no target finds the burn.
	sendHook(w, combat.HookContext{Caster: caster, Spec: combat.HookSpec{
		Kind: combat.HookRemoveDot, Tag: "burn", TargetSelf: true,
	}})
	sendHook(w, combat.HookContext{Caster: caster, Spec: combat.HookSpec{
		Kind: combat.HookRemoveDot, RemoveAllDots: true,
	}})
	w.Tick()
	require.Len(t, dotsOn(w, caster), 1, "no context target, nothing removed")

	sendHook(w, combat.HookContext{Caster: caster, Target: caster, Spec: combat.HookSpec{
		Kind: combat.HookRemoveDot, Tag: "burn",
	}})
	w.Tick()
	require.Empty(t, dotsOn(w, caster), "the context's target loses the burn")
}
