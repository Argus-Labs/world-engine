package combat_test

// Ported from Rampage's shards/gameplay/internal/abilities/systems/dash_damage_taken_test.go.
//
// The dash hook that records the fraction is DashHookSystem's, which the port does not have; the
// player damage path that applies it is. Rampage calls the unexported applyDamageToPlayer from a
// one-off system. Here the hit goes in as an ApplyDamageSignal and runs through
// DamageProcessingSystem and PlayerHealthSystem in a whole tick, so the HP is asserted too.

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/pkg/next/cardinal/cardinaltest"
	"github.com/argus-labs/world-engine/pkg/next/examples/rampage/combat"
)

// A player in a damageTaken dash takes that fraction of each hit; once the dash is over, the full hit.
func TestDashingPlayerTakesTheDamageTakenFraction(t *testing.T) {
	for _, tc := range []struct {
		dashing bool
		want    int
	}{{dashing: true, want: 20}, {dashing: false, want: 50}} {
		w := newCombatWorld(t, combat.Config{})
		player := spawnPlayer(w, w.Player("kid"), "Kid", 100)
		cardinaltest.Set(w, player, combat.DashState{IsDashing: tc.dashing, DamageTakenMultiplier: 0.4})

		cardinaltest.SendSignal(w, combat.ApplyDamageSignal{
			Target:     player,
			Damage:     50,
			EntityType: combat.EntityTypePlayer,
		})
		w.Tick()

		applied := cardinaltest.Events[combat.DamageApplied](w)
		require.Len(t, applied, 1)
		require.Equal(t, tc.want, applied[0].Damage, "dashing %v", tc.dashing)
		require.Equal(t, 100-tc.want, mustGet[combat.Health](t, w, player).HP, "dashing %v", tc.dashing)
	}
}
