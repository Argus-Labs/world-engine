package combat_test

// The dispatch table of the hook executor: Rampage's hookKinds and dispatchHookToSystem
// (shards/gameplay/internal/abilities/systems/hook_executor_system.go:179, :228). Rampage's own
// tests of the table are in movespeed_drop_test.go, ported under that name; this pins the rest of
// it, which the parity oracle replays: the hooks whose systems are outside combat.

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/pkg/next/cardinal/cardinaltest"
	"github.com/argus-labs/world-engine/pkg/next/examples/rampage/combat"
)

func TestHookExecutorPassesOnTheHooksOfSystemsOutsideCombat(t *testing.T) {
	t.Parallel()

	// Every name in Rampage's table but the ones the port handles under a kind of its own.
	outside := []combat.HookKind{
		"dash_hook", "spawn_projectile_hook", "spawnAoE_hook", "spawnOrb_hook", "spawn_vfx_hook",
		"playSound_hook", "camera_shake_hook", "spawnLaser_hook", "knockback_hook",
		"overrideMovementPattern_hook", "spawnConstruct_hook", "spawnWallSegment_hook",
		"modifyProjectileParams_hook", "arc_hook",
	}

	for _, kind := range outside {
		require.True(t, combat.IsDispatchableHookKind(kind), kind)

		w := newCombatWorld(t, combat.Config{})
		caster := spawnPlayer(w, w.Player("caster"), "Caster", 100)
		spec := combat.HookSpec{Kind: kind, Tag: "player_dash", DurationSec: 0.5}

		sendHook(w, combat.HookContext{Caster: caster, Target: caster, AbilityID: "dash", Spec: spec})
		w.Tick()

		dispatched := cardinaltest.Signals[combat.DispatchedHookSignal](w)
		require.Len(t, dispatched, 1, kind)
		require.Equal(t, kind, dispatched[0].Kind)
		require.True(t, sameSpec(spec, dispatched[0].Context.Spec), "%s is passed on as it came", kind)
	}

	// Rampage's executor handles three names itself and sends no hook on for them
	// (hook_executor_system.go:236); the port has none of the three. A name outside the table is a
	// hook nothing handles.
	for _, kind := range []combat.HookKind{
		"gainCombatMana_hook", "reduceCooldown_hook", "ricochet_hook",
		"dash", "applyDamage_hook", combat.HookUnknownForTesting, "",
	} {
		require.False(t, combat.IsDispatchableHookKind(kind), kind)

		w := newCombatWorld(t, combat.Config{})
		caster := spawnPlayer(w, w.Player("caster"), "Caster", 100)

		sendHook(w, combat.HookContext{Caster: caster, Target: caster, Spec: combat.HookSpec{Kind: kind}})
		w.Tick()

		require.Empty(t, cardinaltest.Signals[combat.DispatchedHookSignal](w), "%q is dropped", kind)
	}
}
