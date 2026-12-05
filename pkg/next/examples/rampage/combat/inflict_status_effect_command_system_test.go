package combat_test

// Ported from Rampage's shards/gameplay/internal/abilities/systems/inflict_status_effect_command_system_test.go.
//
// Rampage's tests ask for the status with the server-internal ApplyStatusEffectRequestSystemEvent.
// The port has no such signal: InflictStatusEffectCommandSystem takes the debug command, which runs
// the same per-kind apply, so the tests send the command with debug commands switched on. The
// target is no player, so any sender may name it.
//
// The port always runs BuffManagerSystem, and a buff's clock moves 50 ms a tick where Rampage's
// TestWorld moves it a whole second: the expiry tests run the 20 ticks of the buff's second and
// assert the removal on the last.

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/pkg/next/cardinal"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/cardinaltest"
	"github.com/argus-labs/world-engine/pkg/next/examples/rampage/combat"
)

// buffsOnTarget returns the buffs on target, oldest first.
func buffsOnTarget(w *cardinaltest.World, target cardinal.Entity) []combat.Buff {
	var out []combat.Buff
	for _, b := range buffsOn(w, target) {
		out = append(out, b.Value)
	}

	return out
}

// newInflictStatusEffectWorld returns a running world with debug commands on and one entity that
// can carry a status: it has Health and is no player.
func newInflictStatusEffectWorld(t *testing.T) (*cardinaltest.World, cardinal.Entity) {
	t.Helper()

	w := newCombatWorld(t, combat.Config{})
	cardinaltest.SetSingleton(w, combat.DebugFlags{EnableDebugCommands: true})

	target := w.Spawn("world", combat.Health{HP: 100, MaxHP: 100, BaseMaxHP: 100}, combat.Position{})

	return w, target
}

// inflictStatusEffect sends cmd and runs the tick that applies it.
func inflictStatusEffect(t *testing.T, w *cardinaltest.World, cmd combat.InflictStatusEffectCommand) {
	t.Helper()

	reply := w.Send(w.Player("tester"), cmd)
	w.Tick()
	require.NoError(t, reply.Err())
}

// runBuffSecond runs the ticks of one second of buff time but the last, during which a buff with a
// second left holds, and asserts that it does. The next tick is the one it expires on.
func runBuffSecond(t *testing.T, w *cardinaltest.World, target cardinal.Entity) {
	t.Helper()

	for range combat.ServerTickRateHz - 1 {
		w.Tick()
		require.Len(t, buffsOnTarget(w, target), 1, "the buff holds until its second has passed")
		require.Empty(t, cardinaltest.Events[combat.StatusEffectRemoved](w))
	}
}

func TestInflictStatusEffectSlowedAppliesMovementSpeedBuff(t *testing.T) {
	w, target := newInflictStatusEffectWorld(t)

	inflictStatusEffect(t, w, combat.InflictStatusEffectCommand{
		Target:              target,
		StatusKind:          combat.StatusKindSlowed,
		DurationSeconds:     1,
		MovementSpeedFactor: 0.5,
	})

	buffs := buffsOnTarget(w, target)
	require.Len(t, buffs, 1,
		"a movement_speed Buff must be created (pre-fix: hook rejected, zero buffs)")
	require.Equal(t, combat.BuffTypeMovementSpeed, buffs[0].BuffType)
	require.InDelta(t, float32(-0.5), buffs[0].ModifierAmount, 1e-6,
		"a 0.5 movementSpeedFactor must become a -0.5 (50%) slow")
	require.InDelta(t, float32(1.0), buffs[0].DurationSec, 1e-6)
	require.NotEmpty(t, buffs[0].Tag, "the buff must carry a tag the removal path can key on")

	applied := cardinaltest.Events[combat.StatusEffectApplied](w)
	require.Len(t, applied, 1,
		"exactly one StatusEffectApplied: hook owns emission (buffType-only fix would duplicate)")
	require.Equal(t, buffs[0].Tag, applied[0].EffectID,
		"EffectID must equal the buff's Tag so the later StatusEffectRemoved clears the same icon")
	require.Equal(t, target, applied[0].Target)
	require.Equal(t, combat.StatusKindSlowed, applied[0].StatusKind)
	require.InDelta(t, float32(1.0), applied[0].DurationSeconds, 1e-6)
	require.Empty(t, cardinaltest.Events[combat.StatusEffectRemoved](w), "a fresh apply must not emit a removal")

	speedBoost := cardinaltest.Events[combat.SpeedBoostApplied](w)
	require.Len(t, speedBoost, 1,
		"the hook emits SpeedBoostApplied once for a movement-speed debuff (back-compat event)")
	require.Equal(t, buffs[0].Tag, speedBoost[0].Tag)
	require.InDelta(t, float32(-0.5), speedBoost[0].ModifierAmount, 1e-6)
	require.Equal(t, target, speedBoost[0].Target)
}

func TestInflictStatusEffectAttackDebuffAppliesDamageBuff(t *testing.T) {
	w, target := newInflictStatusEffectWorld(t)

	inflictStatusEffect(t, w, combat.InflictStatusEffectCommand{
		Target:             target,
		StatusKind:         combat.StatusKindAttackDebuff,
		DurationSeconds:    2,
		AttackDamageFactor: 0.7,
	})

	buffs := buffsOnTarget(w, target)
	require.Len(t, buffs, 1, "a damage Buff must be created (pre-fix: hook rejected, zero buffs)")
	require.Equal(t, combat.BuffTypeDamage, buffs[0].BuffType)
	require.InDelta(t, float32(-0.3), buffs[0].ModifierAmount, 1e-6,
		"a 0.7 attackDamageFactor must become a -0.3 (30%) reduction")
	require.InDelta(t, float32(2.0), buffs[0].DurationSec, 1e-6)
	require.NotEmpty(t, buffs[0].Tag)

	applied := cardinaltest.Events[combat.StatusEffectApplied](w)
	require.Len(t, applied, 1,
		"exactly one StatusEffectApplied, emitted by the hook (caller no longer pre-broadcasts a ghost)")
	require.Equal(t, buffs[0].Tag, applied[0].EffectID,
		"EffectID must equal the buff's Tag for a matching later removal")
	require.Equal(t, target, applied[0].Target)
	require.Equal(t, combat.StatusKindAttackDebuff, applied[0].StatusKind)
	require.InDelta(t, float32(2.0), applied[0].DurationSeconds, 1e-6)
	require.Empty(t, cardinaltest.Events[combat.StatusEffectRemoved](w))
	require.Empty(t, cardinaltest.Events[combat.SpeedBoostApplied](w),
		"a damage debuff must not emit the movement-speed-only SpeedBoostApplied event")
}

func TestInflictStatusEffectSlowedExpiresAndRemovesStatusIcon(t *testing.T) {
	w, target := newInflictStatusEffectWorld(t)

	inflictStatusEffect(t, w, combat.InflictStatusEffectCommand{
		Target:              target,
		StatusKind:          combat.StatusKindSlowed,
		DurationSeconds:     1,
		MovementSpeedFactor: 0.5,
	})

	buffs := buffsOnTarget(w, target)
	require.Len(t, buffs, 1, "the slow must be applied on tick 1")
	tag := buffs[0].Tag
	require.NotEmpty(t, tag)

	applied := cardinaltest.Events[combat.StatusEffectApplied](w)
	require.Len(t, applied, 1)
	require.Equal(t, tag, applied[0].EffectID)

	// The slow's one second: it holds for 19 ticks and expires on the 20th.
	runBuffSecond(t, w, target)
	w.Tick()

	removed := cardinaltest.Events[combat.StatusEffectRemoved](w)
	require.Len(t, removed, 1,
		"the slow must expire and broadcast StatusEffectRemoved (pre-fix: no buff, no removal, permanent icon)")
	require.Equal(t, tag, removed[0].EffectID,
		"removal EffectID is the same tag applied used, so the client tears down the icon")
	require.Equal(t, combat.StatusKindSlowed, removed[0].StatusKind)
	require.Equal(t, target, removed[0].Target)
	require.Empty(t, buffsOnTarget(w, target), "the expired buff entity is destroyed")
	require.Empty(t, cardinaltest.Events[combat.StatusEffectApplied](w), "expiry must not re-announce an apply")
}

func TestInflictStatusEffectAttackDebuffExpiresAndRemovesStatusIcon(t *testing.T) {
	w, target := newInflictStatusEffectWorld(t)

	inflictStatusEffect(t, w, combat.InflictStatusEffectCommand{
		Target:             target,
		StatusKind:         combat.StatusKindAttackDebuff,
		DurationSeconds:    1,
		AttackDamageFactor: 0.7,
	})

	buffs := buffsOnTarget(w, target)
	require.Len(t, buffs, 1, "the attack debuff must be applied on tick 1")
	tag := buffs[0].Tag
	require.NotEmpty(t, tag)

	// The debuff's one second: it holds for 19 ticks and expires on the 20th.
	runBuffSecond(t, w, target)
	w.Tick()

	removed := cardinaltest.Events[combat.StatusEffectRemoved](w)
	require.Len(t, removed, 1,
		"the attack debuff must expire and broadcast StatusEffectRemoved (pre-fix: no buff, permanent icon)")
	require.Equal(t, tag, removed[0].EffectID)
	require.Equal(t, combat.StatusKindAttackDebuff, removed[0].StatusKind)
	require.Equal(t, target, removed[0].Target)
	require.Empty(t, buffsOnTarget(w, target))
}

// TestInflictStatusEffectSlowedRemovedByKindClearsMatchingIcon guards the by-kind cleanse route
// (the aura_heal OnAoEEnter path: statusKind "slowed", no effectID). RemoveStatusEffectHookSystem
// must emit StatusEffectRemoved with the buff's full tag — the same EffectID the apply path
// broadcast — or the client never clears the icon.
func TestInflictStatusEffectSlowedRemovedByKindClearsMatchingIcon(t *testing.T) {
	w, target := newInflictStatusEffectWorld(t)

	inflictStatusEffect(t, w, combat.InflictStatusEffectCommand{
		Target:              target,
		StatusKind:          combat.StatusKindSlowed,
		DurationSeconds:     5,
		MovementSpeedFactor: 0.5,
	})

	buffs := buffsOnTarget(w, target)
	require.Len(t, buffs, 1, "the slow must be applied before the cleanse")
	tag := buffs[0].Tag
	require.NotEmpty(t, tag)

	applied := cardinaltest.Events[combat.StatusEffectApplied](w)
	require.Len(t, applied, 1)
	require.Equal(t, tag, applied[0].EffectID)

	// Cleanse by kind, the aura_heal OnAoEEnter route: statusKind "slowed", no effectID.
	sendHook(w, combat.HookContext{
		Target: target,
		Spec:   combat.HookSpec{Kind: combat.HookRemoveStatus, StatusKind: combat.StatusKindSlowed},
	})
	w.Tick()

	removed := cardinaltest.Events[combat.StatusEffectRemoved](w)
	require.Len(t, removed, 1,
		"removing the slow by kind must broadcast StatusEffectRemoved with the buff's full tag")
	require.Equal(t, tag, removed[0].EffectID,
		"StatusEffectRemoved.EffectID must equal StatusEffectApplied.EffectID so the client clears the icon")
	require.Equal(t, combat.StatusKindSlowed, removed[0].StatusKind)
	require.Equal(t, target, removed[0].Target)
	require.Empty(t, buffsOnTarget(w, target), "the cleansed buff entity is destroyed")
}

// TestInflictStatusEffectAttackDebuffRemovedByKindClearsMatchingIcon is the attack_debuff twin of
// the slowed cleanse test above.
func TestInflictStatusEffectAttackDebuffRemovedByKindClearsMatchingIcon(t *testing.T) {
	w, target := newInflictStatusEffectWorld(t)

	inflictStatusEffect(t, w, combat.InflictStatusEffectCommand{
		Target:             target,
		StatusKind:         combat.StatusKindAttackDebuff,
		DurationSeconds:    5,
		AttackDamageFactor: 0.7,
	})

	buffs := buffsOnTarget(w, target)
	require.Len(t, buffs, 1, "the attack debuff must be applied before the cleanse")
	tag := buffs[0].Tag
	require.NotEmpty(t, tag)

	applied := cardinaltest.Events[combat.StatusEffectApplied](w)
	require.Len(t, applied, 1)
	require.Equal(t, tag, applied[0].EffectID)

	sendHook(w, combat.HookContext{
		Target: target,
		Spec:   combat.HookSpec{Kind: combat.HookRemoveStatus, StatusKind: combat.StatusKindAttackDebuff},
	})
	w.Tick()

	removed := cardinaltest.Events[combat.StatusEffectRemoved](w)
	require.Len(t, removed, 1,
		"removing the attack debuff by kind must broadcast StatusEffectRemoved with the buff's full tag")
	require.Equal(t, tag, removed[0].EffectID,
		"StatusEffectRemoved.EffectID must equal StatusEffectApplied.EffectID so the client clears the icon")
	require.Equal(t, combat.StatusKindAttackDebuff, removed[0].StatusKind)
	require.Equal(t, target, removed[0].Target)
	require.Empty(t, buffsOnTarget(w, target), "the cleansed buff entity is destroyed")
}
