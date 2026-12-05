package combat_test

// Ported from Rampage's shards/gameplay/internal/abilities/systems/damage_applied_dot_tick_test.go.
//
// Rampage calls the unexported emitDamageApplied from a one-off system. Here it is a method of
// DamageProcessingSystem, so the same event is produced by a whole tick: an ApplyDamageSignal that
// changes an enemy's health by -5, as the arguments of Rampage's call say, with and without IsDoT.

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/pkg/next/cardinal/cardinaltest"
	"github.com/argus-labs/world-engine/pkg/next/examples/rampage/combat"
)

// A DoT tick's DamageApplied says so, and a hit's does not: clients keep their hit feedback (camera
// shake, haptics, knockback, a boss's hit burst) off every burn tick by it.
func TestDamageAppliedMarksDoTTicks(t *testing.T) {
	t.Parallel()

	for _, dot := range []bool{false, true} {
		w := newCombatWorld(t, combat.Config{})
		caster := w.Spawn("world", combat.Position{})
		target := spawnEnemy(w, "test_mob", 100, combat.Position{})

		cardinaltest.SendSignal(w, combat.ApplyDamageSignal{
			Target:          target,
			Caster:          caster,
			Damage:          -5,
			Tag:             "burn",
			SourceAbilityID: "fire_orb",
			EntityType:      combat.EntityTypeEnemy,
			IsDoT:           dot,
		})
		w.Tick()

		applied := cardinaltest.Events[combat.DamageApplied](w)
		require.Len(t, applied, 1)
		require.Equal(t, dot, applied[0].IsStatusEffectTick, "IsDoT %v", dot)

		// The rest of the event is what Rampage's call passes in.
		require.Equal(t, combat.DamageApplied{
			Target: target, Source: caster, Damage: -5, Tag: "burn", IsStatusEffectTick: dot,
		}, applied[0])
	}
}
