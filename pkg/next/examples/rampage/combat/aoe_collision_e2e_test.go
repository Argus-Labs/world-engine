package combat_test

// Ported from Rampage's shards/gameplay/internal/abilities/systems/aoe_collision_e2e_test.go.
//
// The tests of that file drive AoECollisionSystem, which the port does not have: what an AoE
// overlaps, whom its target type admits and which hooks it raises are M12b. One test goes on from
// the raised hook to the construct's HP, through HookExecutorSystem, ApplyDamageHookSystem and
// DamageProcessingSystem, and those are in the port. Here the test raises the hook the zone raises
// and the rest of the chain runs as it does in the shard.

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/pkg/next/cardinal/cardinaltest"
	"github.com/argus-labs/world-engine/pkg/next/examples/rampage/combat"
)

// TestAoEAppliesDamageToConstructHP wires the hook-execution chain (the on-hit hook of an AoE →
// HookExecutorSystem → ApplyDamageHookSystem → DamageProcessingSystem) and asserts the construct's
// HP actually drops — the end-to-end damage channel the bug report says was silently off. In
// Rampage the bug was that the zone never raised the hook for a construct; the port starts at the
// hook.
func TestAoEAppliesDamageToConstructHP(t *testing.T) {
	w := newCombatWorld(t, combat.Config{})

	// A hostile 200-HP construct at the origin.
	construct := w.Spawn("world",
		combat.ConstructTag{IsAlive: true},
		combat.Health{HP: 200, MaxHP: 200},
		combat.Stats{},
		combat.Position{},
	)

	// What an instant "enemy" zone with no owner and no falloff raises for a construct inside it
	// (aoe_collision.go aoeHookContext): its OnAoEEnter applyDamage hook, damage 50, as an on-hit
	// hook tagged for the construct entity type.
	kit := combat.AbilityKit{AbilityID: "test_aoe_ability"}
	sendHook(w, combat.HookContext{
		Target:     construct,
		AbilityID:  kit.AbilityID,
		Kit:        kit,
		HasKit:     true,
		Spec:       combat.HookSpec{Kind: combat.HookApplyDamage, Damage: 50},
		Trigger:    combat.TriggerOnHit,
		EntityType: combat.EntityTypeConstruct,
		SourceKind: combat.SourceKindAoE,
		AoEFalloff: 1,
	})
	w.Tick()

	updates := cardinaltest.Events[combat.ConstructHealthUpdate](w)
	require.Len(t, updates, 1, "the construct's damage is broadcast on the tick of the hit")
	require.Equal(t, combat.ConstructHealthUpdate{Construct: construct, CurrentHP: 150, MaxHP: 200, Change: -50},
		updates[0])

	// Rampage drives five ticks and reads the HP last seen: the instant zone hits once.
	w.TickN(4)

	// The applyDamage hook carries damage=50. With no caster scaling (caster 0 is not a registered
	// player/owner, so every owner lookup returns neutral) and no falloff, the construct takes 50
	// damage: HP 200 -> 150.
	hp := mustGet[combat.Health](t, w, construct).HP
	require.Equalf(t, 150, hp,
		"construct HP must drop from 200 to 150 after the AoE applyDamage hook; got %d", hp)
}
