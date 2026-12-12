package combat_test

// Ported from Rampage's shards/gameplay/internal/abilities/systems/pet_ability_pipeline_e2e_test.go.
//
// Rampage's test wires three systems into a world: AbilityAcquisitionSystem, which makes the pet's
// ability instance from the catalog; AbilityCooldownSystem, which keeps the instance and moves it
// from Idle to Targeting; and the pets package's PetAbilitySystem, which moves it on to ReadyToCast.
// The port has the second of the three. The instance is therefore seeded as acquisition writes it
// for the event spawnPet emits (magic_missile, an auto-cast ability with one cast, acquired with its
// cooldown started), and the test asserts what AbilityCooldownSystem decides: the pet counts as an
// owner, so its instance is not destroyed as an orphan, and the instance goes from Idle to
// Targeting. Nothing here moves it past Targeting, so that is the phase it is seen in after every
// tick, where Rampage sees ReadyToCast.
//
// The observer system Rampage runs after every tick is a call after every tick here.

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/pkg/next/cardinal"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/cardinaltest"
	"github.com/argus-labs/world-engine/pkg/next/examples/rampage/combat"
)

// TestPetAbilityPipelineAcquiresAndAdvancesToReadyToCast is the guard for the pet ability lifecycle,
// as far as the port carries it. It seeds a pet (an entity with health that is no player and no
// enemy), an enemy within the pet's range, and the pet's magic_missile instance as
// AbilityAcquisitionSystem makes it for the event spawnPet emits, and advances ticks.
//
// Of the guarantees the Rampage test pins, it holds:
//   - #9  the pet is found by the owner lookup the cooldown gates on. Rampage's is an archetype
//     search the pet matched only with BuffList and DoTList; here an owner is any entity with Health.
//   - #10 AbilityCooldownSystem counts the pet as a valid owner, so the instance is NOT flagged
//     orphan and destroyed.
//   - #14 AbilityCooldownSystem drives the auto-cast instance Idle -> Targeting (the path that
//     finishes a cooldown).
//
// #3 (acquisition does not bail and creates the instance) and #15 (PetAbilitySystem drives
// Targeting -> ReadyToCast) belong to systems the port does not have.
func TestPetAbilityPipelineAcquiresAndAdvancesToReadyToCast(t *testing.T) {
	const ticks = 5

	w := newCombatWorld(t, combat.Config{})
	seen := &petE2EState{}

	// Enemy just inside the pet's ability range (20), where Rampage's pet finds its target.
	seen.enemyID = spawnEnemy(w, "test_enemy", 100, combat.Position{X: 5})

	// The pet: it has health and stats, no player owns it, and it is no enemy.
	seen.petID = w.Spawn("world", combat.Health{HP: 100, MaxHP: 100}, combat.Stats{}, combat.Position{})

	// What AbilityAcquisitionSystem creates for the event spawnPet emits,
	// AcquireAbilitySystemEvent{OwnerEntity: pet, AbilityID: "magic_missile", CooldownStarted: true}:
	// magic_missile ships as an auto-cast ability with one cast, and an auto-cast ability starts
	// Idle, with no cooldown left and the cooldown marked as started.
	instance := spawnAbility(w, seen.petID, combat.AbilityKit{AbilityID: "magic_missile"}, combat.AbilityRuntime{
		IsAutoCast:        true,
		Phase:             combat.AbilityPhaseIdle,
		CooldownRemaining: 0,
		CooldownStarted:   true,
		RemainingCasts:    1,
	})

	for range ticks {
		w.Tick()
		seen.observe(t, w, instance)
	}

	// Guarantee #3 is acquisition's; here the instance is the one the test seeded.
	require.NotZero(t, seen.petID, "the test must create the pet entity")
	require.GreaterOrEqual(t, seen.maxInstanceCount, 1, "no ability instance was seen")

	// Guarantee #9: the pet is an owner to the lookup the cooldown gates on.
	require.False(t, seen.ownerLookupFailed, "pet is not an ability owner: it has no Health")

	// Guarantee #10: the instance survived across ticks (cooldown did not destroy it as an orphan).
	// If the cooldown system did not count the pet as an owner, it would destroy the instance on the
	// first tick and the count would drop to 0.
	require.GreaterOrEqual(t, seen.lastInstanceCount, 1,
		"ability instance was destroyed (orphan); AbilityCooldownSystem did not take the pet for an owner")
	require.True(t, w.Alive(seen.enemyID), "the enemy the pet would fire at must still be there")

	// Guarantee #14: the cooldown drove the auto-cast instance Idle -> Targeting, on the first tick.
	// In Rampage Targeting is transient: PetAbilitySystem advances it to ReadyToCast in the same
	// tick, and ReadyToCast is what the test sees. Here nothing takes the instance out of Targeting.
	require.Contains(t, seen.phasesObserved, combat.AbilityPhaseTargeting,
		"instance never reached Targeting. phases observed: %v", seen.phasesObserved)
	require.Equal(t, ticks, seen.phasesObserved[combat.AbilityPhaseTargeting],
		"the instance must be in Targeting after every tick. phases observed: %v", seen.phasesObserved)
	require.Len(t, seen.phasesObserved, 1, "the instance must be seen in no other phase")

	// It got there by finishing its cooldown: the cooldown is no longer marked as started and the
	// cast count is reset for a new cycle.
	require.Equal(t, combat.AbilityRuntime{
		OwnerEntity:    seen.petID,
		IsAutoCast:     true,
		Phase:          combat.AbilityPhaseTargeting,
		RemainingCasts: 1,
	}, mustGet[combat.AbilityRuntime](t, w, instance))
}

// petE2EState is what the test saw of the pet's ability across the ticks.
type petE2EState struct {
	petID             cardinal.Entity
	enemyID           cardinal.Entity
	maxInstanceCount  int
	lastInstanceCount int
	ownerLookupFailed bool
	phasesObserved    map[combat.AbilityPhase]int
}

func (s *petE2EState) notePhase(p combat.AbilityPhase) {
	if s.phasesObserved == nil {
		s.phasesObserved = make(map[combat.AbilityPhase]int)
	}

	s.phasesObserved[p]++
}

// observe records, after a tick: the number of ability instances, the phase of the pet's, and
// whether the pet still is an ability owner.
func (s *petE2EState) observe(t *testing.T, w *cardinaltest.World, instance cardinal.Entity) {
	t.Helper()

	count := abilityInstanceCount(t, w)
	if runtime, ok := cardinaltest.Get[combat.AbilityRuntime](w, instance); ok {
		s.notePhase(runtime.Phase)
	}

	if count > s.maxInstanceCount {
		s.maxInstanceCount = count
	}

	s.lastInstanceCount = count

	if !cardinaltest.Has[combat.Health](w, s.petID) {
		s.ownerLookupFailed = true
	}
}
