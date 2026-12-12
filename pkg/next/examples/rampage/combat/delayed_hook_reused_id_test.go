package combat_test

// Ported from Rampage's shards/gameplay/internal/abilities/systems/delayed_hook_reused_id_test.go.
//
// It covers a delayed hook whose caster or target dies before it runs. Rampage's old Cardinal hands
// a destroyed entity's ID to the next entity it creates, so Rampage sweeps the queue for dead
// references (DelayedEventQueueStaleRefsSystem) and stamps spawn serials to tell an ID that changed
// hands. Here an entity ID carries a generation: the next entity takes the dead one's slot, and the
// old ID names nothing from then on. There is no sweep to run; what the tests keep is what the sweep
// was for, that the hook does not run as, or against, the newcomer. on_kill hooks hit this every
// kill: they are queued for the next tick with the killed mob as target.
//
// The hooks deal damage, and each tick runs the whole schedule, so besides the reference the queue
// hands on the tests also read where the damage landed.

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/pkg/next/cardinal"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/cardinaltest"
	"github.com/argus-labs/world-engine/pkg/next/examples/rampage/combat"
)

const (
	reusedIDMobHP     = 100
	reusedIDHookDmg   = 25
	reusedIDHitMobHP  = reusedIDMobHP - reusedIDHookDmg
	reusedIDHookDelay = 0.5
)

// reusedIDMob spawns a mob that can cast a delayed hook and be hit by one.
func reusedIDMob(w *cardinaltest.World) cardinal.Entity {
	return spawnEnemy(w, "mob", reusedIDMobHP, combat.Position{})
}

// reusedIDHook is a delayed hook that deals damage, so that the entity it runs against shows it.
func reusedIDHook(ctx combat.HookContext) combat.HookContext {
	ctx.Spec = combat.HookSpec{Kind: combat.HookApplyDamage, Damage: reusedIDHookDmg}
	ctx.EntityType = combat.EntityTypeEnemy

	return ctx
}

// killAndReuse models the two ticks: the entity dies at the end of one tick, and the next tick's
// spawn takes its place before the queue runs. It returns the newcomer, which holds the dead
// entity's slot under a new generation.
func killAndReuse(t *testing.T, w *cardinaltest.World, dying cardinal.Entity) cardinal.Entity {
	t.Helper()

	w.Destroy(dying)
	require.False(t, w.Alive(dying))

	reused := reusedIDMob(w)
	require.Equal(t, dying.Index(), reused.Index(), "premise: the next entity takes the destroyed entity's slot")
	require.NotEqual(t, dying, reused, "the slot changed hands under a new generation: the old ID names nothing")

	return reused
}

func TestDelayedHookDoesNotRunAgainstAMobThatReusedItsTargetsID(t *testing.T) {
	w := newCombatWorld(t, combat.Config{})
	caster := reusedIDMob(w)
	target := reusedIDMob(w)
	enqueuePostDamageHook(w, reusedIDHook(combat.HookContext{Caster: caster, Target: target}))

	reused := killAndReuse(t, w, target)
	w.Tick()

	hooks := ranHooks(w)
	require.Len(t, hooks, 1, "the hook still runs; only its dead target is gone")
	require.NotEqual(t, reused, hooks[0].Target,
		"the hook must not land on the new mob that took its dead target's ID")
	require.False(t, w.Alive(hooks[0].Target),
		"the dead target must resolve to nothing, as it did before the ID was reused")
	require.Equal(t, caster, hooks[0].Caster)
	require.Equal(t, reusedIDMobHP, mustGet[combat.Health](t, w, reused).HP,
		"the hook's damage landed on the new mob")
}

// At a boss transition the director destroys every mob and queues the boss before the pre-spawn sweep.
// The queued boss must not keep a dead mob's ID alive for the sweep.
func TestDelayedHookDoesNotRunAgainstABossQueuedAfterItsTargetDied(t *testing.T) {
	w := newCombatWorld(t, combat.Config{})
	caster := reusedIDMob(w)
	target := reusedIDMob(w)
	enqueuePostDamageHook(w, reusedIDHook(combat.HookContext{Caster: caster, Target: target}))

	dead := target
	w.Destroy(target)
	require.False(t, w.Alive(dead))

	boss := spawnBoss(w, "frost_wyvern", reusedIDMobHP, combat.Position{})
	require.Equal(t, dead.Index(), boss.Index(), "premise: the boss takes the dead target's slot")
	w.Tick()

	hooks := ranHooks(w)
	require.Len(t, hooks, 1)
	require.NotEqual(t, boss, hooks[0].Target, "the hook must not land on the boss")
	require.Equal(t, reusedIDMobHP, mustGet[combat.Health](t, w, boss).HP, "the hook's damage landed on the boss")
}

func TestDelayedHookIsDroppedWhenItsCastersIDWasReused(t *testing.T) {
	w := newCombatWorld(t, combat.Config{})
	caster := reusedIDMob(w)
	// With no target the hook hits its caster, so a hook run as the newcomer would hurt it.
	scheduleHook(w, reusedIDHookDelay, reusedIDHook(combat.HookContext{Caster: caster}))

	reused := killAndReuse(t, w, caster)

	for range 20 {
		w.Tick()
		require.Empty(t, ranHooks(w), "a dead caster's hook is skipped, even once another mob holds its ID")
	}

	require.Zero(t, queuedHooks(w).Len(), "the skipped hook is still queued")
	require.Equal(t, reusedIDMobHP, mustGet[combat.Health](t, w, reused).HP, "the hook ran as the new mob")
}

// A target destroyed and reused between two of Rampage's sweeps is alive at both, and only its spawn
// serial shows that the ID changed hands, at the sweep and when the hook runs. Here the generation
// shows it and there is no sweep to run or to leave out: both cases take the one path.
func TestDelayedHookDropsATargetReusedBetweenSweeps(t *testing.T) {
	for _, sweep := range []bool{true, false} {
		w := newCombatWorld(t, combat.Config{})
		caster, target := reusedIDMob(w), reusedIDMob(w)
		enqueuePostDamageHook(w, reusedIDHook(combat.HookContext{Caster: caster, Target: target}))

		dead := target
		w.Destroy(target)
		require.False(t, w.Alive(dead))

		reused := reusedIDMob(w)
		require.Equal(t, dead.Index(), reused.Index(), "premise: the next entity takes the destroyed entity's slot")

		w.Tick()

		hooks := ranHooks(w)
		require.Len(t, hooks, 1)
		require.NotEqualf(t, reused, hooks[0].Target,
			"sweep=%v: the hook landed on the mob that took its target's ID", sweep)
		require.Equal(t, caster, hooks[0].Caster, "a live caster is kept")
		require.Equalf(t, reusedIDMobHP, mustGet[combat.Health](t, w, reused).HP,
			"sweep=%v: the hook's damage landed on the mob that took its target's ID", sweep)
	}
}

func TestDelayedHookKeepsLiveCasterAndTarget(t *testing.T) {
	w := newCombatWorld(t, combat.Config{})
	caster := reusedIDMob(w)
	target := reusedIDMob(w)
	enqueuePostDamageHook(w, reusedIDHook(combat.HookContext{Caster: caster, Target: target}))

	w.Tick()

	hooks := ranHooks(w)
	require.Len(t, hooks, 1)
	require.Equal(t, caster, hooks[0].Caster)
	require.Equal(t, target, hooks[0].Target)
	require.Equal(t, reusedIDHitMobHP, mustGet[combat.Health](t, w, target).HP, "the hook hits its live target")
}

// The projectile feeds the pierce/overkill budget; a reused one would charge an unrelated entity.
func TestDelayedHookDropsAReusedProjectileID(t *testing.T) {
	w := newCombatWorld(t, combat.Config{})
	caster := reusedIDMob(w)
	projectile := reusedIDMob(w)
	enqueuePostDamageHook(w, reusedIDHook(combat.HookContext{Caster: caster, Projectile: projectile}))

	reused := killAndReuse(t, w, projectile)
	w.Tick()

	hooks := ranHooks(w)
	require.Len(t, hooks, 1)
	require.NotEqual(t, reused, hooks[0].Projectile)
	require.False(t, w.Alive(hooks[0].Projectile))
}
