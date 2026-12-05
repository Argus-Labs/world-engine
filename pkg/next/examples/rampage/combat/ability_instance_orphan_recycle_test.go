package combat_test

// Ported from Rampage's shards/gameplay/internal/abilities/systems/ability_instance_orphan_recycle_test.go.
//
// Rampage guards against a ghost ability instance that outlives its owner and binds to whatever
// entity is handed the owner's recycled ID. Its fix destroys the owner's instances eagerly at every
// destroy site (DestroyAbilityInstancesOn) and keeps the lazy orphan check of AbilityCooldownSystem
// as a backstop.
//
// Here an ability instance is a child entity of its owner, so destroying the owner is the eager
// teardown: w.Destroy(owner) stands for DestroyAbilityInstancesOn. An entity ID carries a
// generation, so the next entity takes the dead owner's slot but never its ID; the recycle premise
// is asserted on the slot. A mob dies by taking lethal damage, which is what makes
// EnemyCleanupSystem run: a test cannot hand it a death signal. The lazy check is reached with an
// instance that is not a child of its owner.

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/pkg/next/cardinal"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/cardinaltest"
	"github.com/argus-labs/world-engine/pkg/next/examples/rampage/combat"
)

// cooldownTickSeconds is the cooldown one AbilityCooldownSystem pass spends at the neutral tick
// multiplier.
const cooldownTickSeconds = float32(1.0 / combat.ServerTickRateHz)

// spawnAbilityOwner spawns a mob that can own abilities.
func spawnAbilityOwner(w *cardinaltest.World) cardinal.Entity {
	return spawnEnemy(w, "slime", 100, combat.Position{})
}

// createOwnedAbilityInstance creates an AbilityInstance entity (with its AbilityRuntime) owned by
// owner, armed as an auto-cast ability whose cooldown has elapsed so the cooldown system would
// advance it Idle -> Targeting on the next tick. Returns the ability entity.
func createOwnedAbilityInstance(w *cardinaltest.World, owner cardinal.Entity, abilityID string) cardinal.Entity {
	return spawnAbility(w, owner, combat.AbilityKit{AbilityID: abilityID}, combat.AbilityRuntime{
		IsAutoCast:        true,
		Phase:             combat.AbilityPhaseIdle,
		CooldownStarted:   false,
		CooldownRemaining: 0,
	})
}

// abilityInstanceCount counts every live AbilityInstance entity.
func abilityInstanceCount(t *testing.T, w *cardinaltest.World) int {
	t.Helper()

	table, ok := w.Shard().View().TableByName("combat.AbilityInstance")
	require.True(t, ok, "the shard has no AbilityInstance table")

	return table.Len()
}

// killThroughEnemyCleanup deals mob a lethal blow and runs the tick in which DamageProcessingSystem
// reports its death and EnemyCleanupSystem destroys it.
func killThroughEnemyCleanup(w *cardinaltest.World, mob cardinal.Entity) {
	cardinaltest.SendSignal(w, combat.ApplyDamageSignal{Target: mob, Damage: 1_000_000})
	w.Tick()
}

// spawnIntoSlotOf spawns mobs until one takes the slot the destroyed entity gone had, and returns
// it. A destroyed owner frees its own slot and one for each of its instances, so the slot may not be
// the first one handed out.
func spawnIntoSlotOf(t *testing.T, w *cardinaltest.World, gone cardinal.Entity) cardinal.Entity {
	t.Helper()

	for range 8 {
		if e := spawnAbilityOwner(w); e.Index() == gone.Index() {
			return e
		}
	}

	t.Fatalf("premise: no new entity took the slot of the destroyed entity %v", gone)

	return 0
}

// TestDestroyAbilityInstancesOn_RemovesOnlyOwnersInstances pins the eager teardown at the heart of
// the fix: it destroys every AbilityInstance whose owner is the departing one, and leaves instances
// belonging to other owners untouched.
func TestDestroyAbilityInstancesOn_RemovesOnlyOwnersInstances(t *testing.T) {
	t.Parallel()

	w := newCombatWorld(t, combat.Config{})

	ownerA := spawnAbilityOwner(w)
	ownerB := spawnAbilityOwner(w)
	a1 := createOwnedAbilityInstance(w, ownerA, "a1")
	a2 := createOwnedAbilityInstance(w, ownerA, "a2")
	b1 := createOwnedAbilityInstance(w, ownerB, "b1")
	require.Equal(t, 3, abilityInstanceCount(t, w))

	w.Destroy(ownerA)

	require.False(t, w.Alive(a1), "owner A's first instance must be destroyed with A")
	require.False(t, w.Alive(a2), "owner A's second instance must be destroyed with A")
	require.True(t, w.Alive(b1), "owner B's instance must survive A's teardown")
	require.Equal(t, 1, abilityInstanceCount(t, w), "only owner B's instance remains")
}

// TestDestroyAbilityInstancesOn_NoInstancesIsNoOp confirms the teardown is safe on an owner that
// owns no abilities (the common case at most destroy sites): it destroys no instance.
func TestDestroyAbilityInstancesOn_NoInstancesIsNoOp(t *testing.T) {
	t.Parallel()

	w := newCombatWorld(t, combat.Config{})

	owner := spawnAbilityOwner(w)
	other := spawnAbilityOwner(w)
	otherInst := createOwnedAbilityInstance(w, other, "other")

	w.Destroy(owner)

	require.Equal(t, 1, abilityInstanceCount(t, w), "an owner with no abilities destroys nothing")
	require.True(t, w.Alive(otherInst), "an unrelated owner's instance is untouched")
}

// TestGhostAbilityDoesNotSurviveOwnerIDRecycle is the regression test for the bug. A mob (owner A)
// dies through EnemyCleanupSystem, and the next enemy (B) takes A's slot. In Rampage, before the
// fix, the lazy orphan check saw B holding A's ID and treated A's ability instance as still owned,
// so the ghost survived and kept being driven, targeting and casting as B. EnemyCleanupSystem
// destroys A's AbilityInstance entities with A, so the ghost is gone before B ever takes the slot,
// and the subsequent cooldown tick has nothing to drive.
func TestGhostAbilityDoesNotSurviveOwnerIDRecycle(t *testing.T) {
	t.Parallel()

	w := newCombatWorld(t, combat.Config{})

	ownerA := spawnAbilityOwner(w)
	ghost := createOwnedAbilityInstance(w, ownerA, "mob_basic_attack")

	// While A is alive the cooldown system must not flag the instance as an orphan.
	cardinaltest.RunSystem[combat.AbilityCooldownSystem](w)
	require.True(t, w.Alive(ghost), "a live owner's instance is not an orphan")

	// A dies through EnemyCleanupSystem, which destroys A's ability instances with it.
	killThroughEnemyCleanup(w, ownerA)
	require.False(t, w.Alive(ownerA), "the mob is destroyed")
	require.False(t, w.Alive(ghost),
		"A's ability instance must be destroyed with A, not left for the lazy check")

	// The next enemy created takes A's freed slot. In Rampage that hands it A's ID, the premise
	// that defeated the old membership check by numeric ID. Here the slot is reused under a new
	// generation, so B's ID is not A's.
	recycled := spawnIntoSlotOf(t, w, ownerA)
	require.Equal(t, ownerA.Index(), recycled.Index(),
		"premise: a destroyed entity's slot is reused for a later one")
	require.NotEqual(t, ownerA, recycled, "the reused slot carries a new generation, so A's ID names nothing")

	// The cooldown tick that previously re-drove the ghost as B must find nothing to drive.
	cardinaltest.RunSystem[combat.AbilityCooldownSystem](w)
	require.False(t, w.Alive(ghost),
		"the ghost must not survive the recycle and bind to B")
	require.Equal(t, 0, abilityInstanceCount(t, w),
		"no ability instance may remain for an entity that never acquired it")
}

// TestLazyOrphanCheckStillDestroysOrphanWithoutRecycle confirms the eager teardown did not disable
// the defense-in-depth lazy check: when an owner is destroyed through a path the eager teardown
// does not cover and its slot is not yet reused, the cooldown system still flags the instance as an
// orphan and destroys it. Here the uncovered path is an instance that is not a child of its owner,
// which no destroy cascades to.
func TestLazyOrphanCheckStillDestroysOrphanWithoutRecycle(t *testing.T) {
	t.Parallel()

	w := newCombatWorld(t, combat.Config{})

	owner := spawnAbilityOwner(w)
	inst := w.Spawn("world",
		combat.AbilityInstance{Owner: owner, Kit: combat.AbilityKit{AbilityID: "leftover"}, NumberOfCasts: 1},
		combat.AbilityRuntime{OwnerEntity: owner, IsAutoCast: true, Phase: combat.AbilityPhaseIdle},
	)

	// Destroy the owner directly: no eager teardown reaches the instance and nothing takes the
	// freed slot before the cooldown tick runs.
	w.Destroy(owner)
	require.False(t, w.Alive(owner))
	require.True(t, w.Alive(inst), "premise: the instance was not destroyed with its owner")

	cardinaltest.RunSystem[combat.AbilityCooldownSystem](w)

	require.False(t, w.Alive(inst),
		"the lazy orphan check must still destroy an instance whose owner is gone and not recycled")
	require.Equal(t, 0, abilityInstanceCount(t, w))
}

// TestLiveOwnerInstanceIsNotFlaggedOrphan guards against the fix over-reaching: an ability whose
// owner is alive must survive a cooldown tick with its phase advanced, exactly as before.
func TestLiveOwnerInstanceIsNotFlaggedOrphan(t *testing.T) {
	t.Parallel()

	w := newCombatWorld(t, combat.Config{})

	owner := spawnAbilityOwner(w)
	inst := createOwnedAbilityInstance(w, owner, "live_owner_ability")

	cardinaltest.RunSystem[combat.AbilityCooldownSystem](w)

	require.True(t, w.Alive(inst), "a live owner's instance must not be destroyed")
	require.Equal(t, 1, abilityInstanceCount(t, w))

	runtime, ok := cardinaltest.Get[combat.AbilityRuntime](w, inst)
	require.True(t, ok)
	require.Equal(t, combat.AbilityPhaseTargeting, runtime.Phase,
		"the auto-cast ability advanced Idle -> Targeting for its live owner")
}

// createOwnedActiveAbilityInstance creates a NON-auto-cast ("active") ability instance for owner
// whose cooldown is armed with remaining seconds left, so the cooldown tick that runs it to zero
// emits ActiveAbilityCooldownFinished{Owner: owner} (the broadcast a ghost would misattribute to
// the recycled holder). Returns the ability entity.
func createOwnedActiveAbilityInstance(
	w *cardinaltest.World, owner cardinal.Entity, abilityID string, remaining float32,
) cardinal.Entity {
	return spawnAbility(w, owner, combat.AbilityKit{AbilityID: abilityID}, combat.AbilityRuntime{
		IsAutoCast:        false,
		Phase:             combat.AbilityPhaseIdle,
		CooldownStarted:   true,
		CooldownRemaining: remaining,
	})
}

// cooldownFinishedBroadcastsFor returns the ActiveAbilityCooldownFinished broadcasts the last tick
// emitted whose owner is id (the owner a ghost would misattribute to).
func cooldownFinishedBroadcastsFor(w *cardinaltest.World, id cardinal.Entity) []combat.ActiveAbilityCooldownFinished {
	var out []combat.ActiveAbilityCooldownFinished

	for _, e := range cardinaltest.Events[combat.ActiveAbilityCooldownFinished](w) {
		if e.Owner == id {
			out = append(out, e)
		}
	}

	return out
}

// TestGhostAbilityEmitsNoCooldownBroadcastAfterRecycle is the e2e test for the misattribution
// symptom: an active ability whose cooldown is about to finish, owned by mob A; A dies through
// EnemyCleanupSystem (which destroys A's instances with it); the next enemy B takes A's slot; the
// next AbilityCooldownSystem tick must NOT emit any ActiveAbilityCooldownFinished (or
// AbilityCooldownReduced) broadcast for A or for B, because the instance is gone. In Rampage,
// before the fix, the instance survived the recycle and finishCooldown emitted
// ActiveAbilityCooldownFinished for A's ID, which by then named B.
//
// The tick in which A dies runs AbilityCooldownSystem before the damage that kills it, so the
// ability is armed one tick longer than in Rampage: it is still cooling down when A dies and would
// finish on the next cooldown pass.
func TestGhostAbilityEmitsNoCooldownBroadcastAfterRecycle(t *testing.T) {
	t.Parallel()

	w := newCombatWorld(t, combat.Config{})

	ownerA := spawnAbilityOwner(w)
	createOwnedActiveAbilityInstance(w, ownerA, "mob_active_ability", 0.04+cooldownTickSeconds)

	// A dies through EnemyCleanupSystem, which destroys A's ability instances with it.
	killThroughEnemyCleanup(w, ownerA)
	require.Empty(t, cardinaltest.Events[combat.ActiveAbilityCooldownFinished](w),
		"premise: the cooldown had not finished when A died")

	// The next enemy takes A's freed slot: the premise that defeated the old membership check.
	recycled := spawnIntoSlotOf(t, w, ownerA)
	require.Equal(t, ownerA.Index(), recycled.Index(), "premise: A's slot is reused for the next enemy B")

	// The cooldown tick that previously re-drove the ghost and emitted the misattributed
	// ActiveAbilityCooldownFinished must now emit nothing for the recycled slot.
	cardinaltest.RunSystem[combat.AbilityCooldownSystem](w)

	require.Empty(t, cooldownFinishedBroadcastsFor(w, ownerA),
		"no ActiveAbilityCooldownFinished may carry A's ID — the ghost must not misattribute to B")
	require.Empty(t, cooldownFinishedBroadcastsFor(w, recycled),
		"no ActiveAbilityCooldownFinished may name B, which never acquired the ability")
	require.Empty(t, cardinaltest.Events[combat.AbilityCooldownReduced](w),
		"no AbilityCooldownReduced broadcast may be emitted for the destroyed owner's ability")
	require.Equal(t, 0, abilityInstanceCount(t, w),
		"no ability instance may remain for an entity that never acquired it")
}

// TestLiveOwnerAbilityEmitsCooldownFinishedBroadcast is the happy-path e2e: a live owner's active
// ability whose cooldown finishes must still emit ActiveAbilityCooldownFinished with that owner,
// exactly as before the fix, so the fix did not regress the live broadcast.
func TestLiveOwnerAbilityEmitsCooldownFinishedBroadcast(t *testing.T) {
	t.Parallel()

	w := newCombatWorld(t, combat.Config{})

	owner := spawnAbilityOwner(w)
	// dt is 1/20 = 0.05; arm a sub-tick cooldown so one AbilityCooldownSystem tick runs it to 0 and
	// emits ActiveAbilityCooldownFinished for the non-auto-cast ability.
	inst := createOwnedActiveAbilityInstance(w, owner, "live_owner_active_ability", 0.04)

	cardinaltest.RunSystem[combat.AbilityCooldownSystem](w)

	require.True(t, w.Alive(inst), "a live owner's active ability must survive its cooldown finish")

	finished := cooldownFinishedBroadcastsFor(w, owner)
	require.Len(t, finished, 1, "the live owner's finished cooldown must emit exactly one broadcast")
	require.Equal(t, "live_owner_active_ability", finished[0].AbilityID)
}
