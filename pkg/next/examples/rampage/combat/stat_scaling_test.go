package combat_test

// Tests of the stat-scaling step of the hook executor: Rampage's
// shards/gameplay/internal/abilities/systems/stat_scaling.go and internal/scaling/stat_scaling.go.
//
// Rampage's abilities/systems package has no test file for the step. The two rule tests at the end
// are ported from internal/scaling/stat_scaling_test.go. The rest pin what
// hook_executor_system.go:78 does to a hook on its way through the executor, with the heal aura's
// shipped rules: the case the parity oracle caught (parity/DIVERGENCES.md, divergence 2).

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/pkg/next/cardinal"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/cardinaltest"
	"github.com/argus-labs/world-engine/pkg/next/examples/rampage/combat"
)

const healTag = "active_healing"

// healAuraKit is the heal aura with the two scaling rules it ships with: every point of supportive
// potency adds 0.08 to the heal, and every level past the first 3%, rounded up.
func healAuraKit() combat.AbilityKit {
	return combat.AbilityKit{
		AbilityID: "aura_heal",
		Scaling: cardinal.ListOf(
			combat.ScalingRule{
				Tag: healTag, Stat: combat.ScalingStatSupportivePotency, Target: "damagePerTick",
				Operation: combat.ScalingOperationAdd, PerPoint: -0.08,
			},
			combat.ScalingRule{
				Tag: healTag, Stat: combat.ScalingStatPlayerLevel, Target: "damagePerTick",
				Operation: combat.ScalingOperationMultiply, Baseline: 1, PerPoint: 0.03, RoundUp: true,
			},
		),
	}
}

// healAuraHook is the aura's apply-DoT hook as authored: 80 healed a tick.
func healAuraHook() combat.HookSpec {
	return combat.HookSpec{
		Kind: combat.HookApplyDot, Tags: cardinal.ListOf(healTag),
		Damage: -80, DurationSec: 3, TickIntervalSec: 1, StackBehavior: combat.StackBehaviorStack,
		Tag: "aura_heal_effect",
	}
}

// spawnScalingPlayer spawns a player with the stats a scaling rule reads. level 0 is a player
// whose level was never set.
func spawnScalingPlayer(w *cardinaltest.World, stats combat.Stats, level int) cardinal.Entity {
	owner := w.Player("owner")

	return w.Spawn(owner,
		combat.PlayerTag{Owner: owner, Nickname: "Owner", Level: level},
		combat.Health{HP: 100, MaxHP: 1000, BaseMaxHP: 1000},
		combat.Position{},
		stats,
	)
}

// executorOutput runs HookExecutorSystem alone on one hook and returns the hook as it dispatched it.
func executorOutput(t *testing.T, w *cardinaltest.World, ctx combat.HookContext) combat.HookSpec {
	t.Helper()

	cardinaltest.SendSignal(w, combat.ExecuteHookSignal{Context: ctx})
	cardinaltest.RunSystem[combat.HookExecutorSystem](w)

	dispatched := cardinaltest.Signals[combat.DispatchedHookSignal](w)
	require.Len(t, dispatched, 1, "the executor dispatches the hook")

	return dispatched[0].Context.Spec
}

func TestHookExecutorScalesTaggedParametersFromOwnerStats(t *testing.T) {
	t.Parallel()

	recorded := combat.Stats{Power: 500, OffensivePotency: 500, SupportivePotency: 500, Focus: 500}

	// Each case builds the context the executor is given; want is the heal it dispatches.
	for name, tc := range map[string]struct {
		build func(w *cardinaltest.World) combat.HookContext
		want  float32
	}{
		// The recorded run: -80 - 500*0.08 = -120, and level 1 leaves it there.
		"a player at the stats of the recorded run": {
			build: func(w *cardinaltest.World) combat.HookContext {
				return combat.HookContext{Caster: spawnScalingPlayer(w, recorded, 1)}
			},
			want: -120,
		},
		// -120 * (1 + 3*0.03) = -130.8, rounded away from zero.
		"a level past the first, rounded up": {
			build: func(w *cardinaltest.World) combat.HookContext {
				return combat.HookContext{Caster: spawnScalingPlayer(w, recorded, 4)}
			},
			want: -131,
		},
		"a player with no level scales as level 1": {
			build: func(w *cardinaltest.World) combat.HookContext {
				return combat.HookContext{Caster: spawnScalingPlayer(w, recorded, 0)}
			},
			want: -120,
		},
		"a player with no potency keeps the authored heal": {
			build: func(w *cardinaltest.World) combat.HookContext {
				return combat.HookContext{Caster: spawnScalingPlayer(w, combat.Stats{}, 1)}
			},
			want: -80,
		},
		"an enemy's hook does not scale, whatever stats it has": {
			build: func(w *cardinaltest.World) combat.HookContext {
				enemy := spawnEnemy(w, "slime", 100, combat.Position{})
				cardinaltest.Set(w, enemy, recorded)

				return combat.HookContext{Caster: enemy}
			},
			want: -80,
		},
		"a hook without the rule's tag": {
			build: func(w *cardinaltest.World) combat.HookContext {
				hook := healAuraHook()
				hook.Tags = cardinal.ListOf("Damage")

				return combat.HookContext{Caster: spawnScalingPlayer(w, recorded, 4), Spec: hook}
			},
			want: -80,
		},
		"a tag written in another case, with spaces": {
			build: func(w *cardinaltest.World) combat.HookContext {
				hook := healAuraHook()
				hook.Tags = cardinal.ListOf("Damage", " Active_Healing ")

				return combat.HookContext{Caster: spawnScalingPlayer(w, recorded, 4), Spec: hook}
			},
			want: -131,
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			w := newCombatWorld(t, combat.Config{})
			ctx := tc.build(w)
			ctx.Target = ctx.Caster
			ctx.AbilityID = "aura_heal"
			ctx.Kit, ctx.HasKit = healAuraKit(), true

			if ctx.Spec.Kind == "" {
				ctx.Spec = healAuraHook()
			}

			authored := ctx.Spec
			got := executorOutput(t, w, ctx)
			require.InDelta(t, tc.want, got.Damage, 1e-4)

			// Nothing but the rule's target changes.
			got.Damage = authored.Damage
			require.True(t, sameSpec(authored, got), "dispatched %+v, authored %+v", got, authored)
		})
	}
}

// A hook that carries no ability instance has no rules to scale by.
func TestHookWithoutAKitIsNotScaled(t *testing.T) {
	t.Parallel()

	w := newCombatWorld(t, combat.Config{})
	player := spawnScalingPlayer(w, combat.Stats{SupportivePotency: 500}, 4)

	got := executorOutput(t, w, combat.HookContext{
		Caster: player, Target: player, Spec: healAuraHook(), Kit: healAuraKit(), HasKit: false,
	})
	require.InDelta(t, -80, got.Damage, 0)
}

// A rule names its target by the parameter's authored name, and reaches it only on a hook that
// authors it. A typed HookSpec holds 0 for a parameter left out, so a field at 0 is left alone.
func TestScalingRuleReachesOnlyAParameterTheHookAuthors(t *testing.T) {
	t.Parallel()

	rule := func(target string) combat.ScalingRule {
		return combat.ScalingRule{
			Tag: "t", Stat: combat.ScalingStatPower, Target: target,
			Operation: combat.ScalingOperationAdd, Baseline: 500, PerPoint: 0.1,
		}
	}

	// Power 600 is 100 over the baseline: an add of 10 where the rule applies.
	for name, tc := range map[string]struct {
		target string
		hook   combat.HookSpec
		read   func(combat.HookSpec) float32
		want   float32
	}{
		"damage of an apply-damage hook": {
			target: "damage", hook: combat.HookSpec{Kind: combat.HookApplyDamage, Damage: 16.5},
			read: func(s combat.HookSpec) float32 { return s.Damage }, want: 26.5,
		},
		"damagePerTick is not a parameter of an apply-damage hook": {
			target: "damagePerTick", hook: combat.HookSpec{Kind: combat.HookApplyDamage, Damage: 16.5},
			read: func(s combat.HookSpec) float32 { return s.Damage }, want: 16.5,
		},
		"damagePerTick of an apply-DoT hook": {
			target: "damagePerTick", hook: combat.HookSpec{Kind: combat.HookApplyDot, Damage: 6, DurationSec: 2},
			read: func(s combat.HookSpec) float32 { return s.Damage }, want: 16,
		},
		"damage is not a parameter of an apply-DoT hook": {
			target: "damage", hook: combat.HookSpec{Kind: combat.HookApplyDot, Damage: 6, DurationSec: 2},
			read: func(s combat.HookSpec) float32 { return s.Damage }, want: 6,
		},
		"powerModifier": {
			target: "powerModifier", hook: combat.HookSpec{Kind: combat.HookApplyDamage, Damage: 1, ModifierAmount: 9.75},
			read: func(s combat.HookSpec) float32 { return s.ModifierAmount }, want: 19.75,
		},
		"duration": {
			target: "duration", hook: combat.HookSpec{Kind: combat.HookApplyStun, DurationSec: 1.5},
			read: func(s combat.HookSpec) float32 { return s.DurationSec }, want: 11.5,
		},
		"a duration the hook leaves out": {
			target: "duration", hook: combat.HookSpec{Kind: combat.HookApplyDamage, Damage: 1},
			read: func(s combat.HookSpec) float32 { return s.DurationSec }, want: 0,
		},
		"a parameter the port has no field for": {
			target: "radius", hook: combat.HookSpec{Kind: combat.HookApplyDamage, Damage: 1},
			read: func(s combat.HookSpec) float32 { return s.Damage }, want: 1,
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			w := newCombatWorld(t, combat.Config{})
			player := spawnScalingPlayer(w, combat.Stats{Power: 600}, 1)

			tc.hook.Tags = cardinal.ListOf("t")
			got := executorOutput(t, w, combat.HookContext{
				Caster: player, Target: player, Spec: tc.hook, HasKit: true,
				Kit: combat.AbilityKit{AbilityID: "a", Scaling: cardinal.ListOf(rule(tc.target))},
			})
			require.InDelta(t, tc.want, tc.read(got), 1e-4)
		})
	}
}

// Focus reaches a rule with the player's focus wildcard in it. Power does not take a wildcard
// here: a power wildcard is already in Stats.Power (stat_scaling.go:143).
func TestFocusScalingTakesTheFocusWildcard(t *testing.T) {
	t.Parallel()

	kit := combat.AbilityKit{AbilityID: "a", Scaling: cardinal.ListOf(combat.ScalingRule{
		Tag: "t", Stat: combat.ScalingStatFocus, Target: "duration",
		Operation: combat.ScalingOperationAdd, Baseline: 500, PerPoint: 0.01,
	})}
	hook := combat.HookSpec{Kind: combat.HookApplyStun, Tags: cardinal.ListOf("t"), DurationSec: 3}

	for name, tc := range map[string]struct {
		wildcard float32
		want     float32
	}{
		"no wildcard":        {wildcard: 0, want: 3},
		"a wildcard of 1.5":  {wildcard: 1.5, want: 5.5}, // focus 750: 250 over the baseline
		"a wildcard under 1": {wildcard: 0.8, want: 2},   // focus 400: 100 under it
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			w := newCombatWorld(t, combat.Config{})
			player := spawnScalingPlayer(w, combat.Stats{Focus: 500}, 1)
			cardinaltest.Set(w, player, combat.PlayerWildcards{FocusMultiplier: tc.wildcard})

			got := executorOutput(t, w, combat.HookContext{
				Caster: player, Target: player, Spec: hook, Kit: kit, HasKit: true,
			})
			require.InDelta(t, tc.want, got.DurationSec, 1e-4)
		})
	}
}

// A delayed hook waits unscaled and is scaled from the owner's stats on the tick it runs
// (hook_executor_system.go:76).
func TestDelayedHookIsScaledWhenItRuns(t *testing.T) {
	w := newCombatWorld(t, combat.Config{})
	player := spawnScalingPlayer(w, combat.Stats{SupportivePotency: 500}, 1)

	hook := healAuraHook()
	hook.PreExecuteDelaySec = 0.1 // two ticks

	sendHook(w, combat.HookContext{
		Caster: player, Target: player, AbilityID: "aura_heal", Spec: hook, Kit: healAuraKit(), HasKit: true,
	})
	w.Tick()

	require.Empty(t, cardinaltest.Signals[combat.DispatchedHookSignal](w), "the hook waits")

	waiting := cardinaltest.GetSingleton[combat.DelayedQueue](w).Hooks
	require.Equal(t, 1, waiting.Len())
	require.InDelta(t, -80, waiting.At(0).Context.Spec.Damage, 0, "it waits as authored")

	// The owner's potency doubles while the hook waits.
	cardinaltest.Set(w, player, combat.Stats{SupportivePotency: 1000})
	w.Tick()
	require.Empty(t, cardinaltest.Signals[combat.DispatchedHookSignal](w), "one tick is not the delay")

	w.Tick()

	dispatched := cardinaltest.Signals[combat.DispatchedHookSignal](w)
	require.Len(t, dispatched, 1)
	require.InDelta(t, -160, dispatched[0].Context.Spec.Damage, 1e-4, "-80 - 1000*0.08")

	// The heal it applies is the scaled one.
	dots := dotsOn(w, player)
	require.Len(t, dots, 1)
	require.Equal(t, -160, dots[0].Value.DamagePerTick)
}

// The rules reach the hooks a kill or a crit runs later: the damage carries them on. A kit with
// neither trigger carries none, as Rampage's kill trigger is empty for such an ability
// (kill_trigger_snapshot.go:59).
func TestDamageCarriesScalingRulesOnlyForItsFollowUps(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		onKill, onCrit bool
		want           int
	}{
		"neither trigger":   {want: 0},
		"an on-kill hook":   {onKill: true, want: 2},
		"an on-crit hook":   {onCrit: true, want: 2},
		"both of the hooks": {onKill: true, onCrit: true, want: 2},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			w := newCombatWorld(t, combat.Config{})
			player := spawnScalingPlayer(w, combat.Stats{DamageDealtMultiplier: 1}, 1)
			target := spawnEnemy(w, "slime", 1000, combat.Position{})

			followUp := cardinal.ListOf(combat.HookSpec{Kind: combat.HookApplyDamage, Damage: 1})
			kit := healAuraKit()

			if tc.onKill {
				kit.OnKill = followUp
			}

			if tc.onCrit {
				kit.OnCrit = followUp
			}

			for _, hook := range []combat.HookSpec{
				{Kind: combat.HookApplyDamage, Damage: 5},
				{Kind: combat.HookApplyDot, Damage: 5, DurationSec: 3, TickIntervalSec: 1, Tag: "burn"},
			} {
				sendHook(w, combat.HookContext{
					Caster: player, Target: target, AbilityID: kit.AbilityID, Spec: hook, Kit: kit, HasKit: true,
					EntityType: combat.EntityTypeEnemy,
				})
			}

			w.Tick()

			damage := cardinaltest.Signals[combat.ApplyDamageSignal](w)
			require.Len(t, damage, 1)
			require.Equal(t, tc.want, damage[0].Kit.Scaling.Len(), "on the damage event")

			dots := dotsOn(w, target)
			require.Len(t, dots, 1)
			require.Equal(t, tc.want, dots[0].Value.Kit.Scaling.Len(), "on the DoT")
		})
	}
}

// Ported from Rampage's internal/scaling/stat_scaling_test.go.
//
// Two rules on one target, applied in order, off player_level: add +1 per level over baseline 1
// capped at 7, then multiply by 1.8% per level over baseline 2, clamped to [6, 9].
//
// Level 1 is the case worth keeping: the multiply alone drops 6 to 5.892, and only Min lifts it
// back. A regression that ignored HasMin would shorten the first level of every run.
func TestPlayerLevelRulesComposeInOrder(t *testing.T) {
	t.Parallel()

	rules := []combat.ScalingRule{
		{
			Stat:      combat.ScalingStatPlayerLevel,
			Operation: combat.ScalingOperationAdd,
			Baseline:  1,
			PerPoint:  1,
			Max:       7,
			HasMax:    true,
		},
		{
			Stat:      combat.ScalingStatPlayerLevel,
			Operation: combat.ScalingOperationMultiply,
			Baseline:  2,
			PerPoint:  0.018,
			Min:       6,
			HasMin:    true,
			Max:       9,
			HasMax:    true,
		},
	}

	for _, tc := range []struct {
		level int
		want  float32
	}{
		{level: 1, want: 6}, // 6 x 0.982 = 5.892, lifted by Min
		{level: 2, want: 7},
		{level: 6, want: 7.504},
		{level: 10, want: 8.008},
		{level: 18, want: 9}, // 7 x 1.288 = 9.016, cut by Max
		{level: 30, want: 9},
	} {
		got := float32(6)
		stats := combat.ScalingStats{PlayerLevel: tc.level}

		for i, rule := range rules {
			var applied bool

			got, applied = combat.ApplyScalingRule(got, rule, stats)
			if !applied {
				t.Fatalf("level %d: rule %d did not apply", tc.level, i)
			}
		}

		if diff := got - tc.want; diff > 0.001 || diff < -0.001 {
			t.Errorf("level %d: got %v, want %v", tc.level, got, tc.want)
		}
	}
}

// Ported from Rampage's internal/scaling/stat_scaling_test.go.
//
// Authors write the level stat three ways, and the stat lookup folds all of them. A rule that
// names it the second or third way must not silently fail to apply and leave the value unscaled.
func TestPlayerLevelAliasesResolve(t *testing.T) {
	t.Parallel()

	for _, stat := range []string{combat.ScalingStatPlayerLevel, "playerlevel", "level", "Player_Level"} {
		rule := combat.ScalingRule{
			Stat:      stat,
			Operation: combat.ScalingOperationAdd,
			Baseline:  1,
			PerPoint:  2,
		}

		got, applied := combat.ApplyScalingRule(1, rule, combat.ScalingStats{PlayerLevel: 4})
		if !applied {
			t.Fatalf("stat %q did not resolve", stat)
		}

		if got != 7 { // 1 + (4-1) x 2
			t.Errorf("stat %q: got %v, want 7", stat, got)
		}
	}
}

// A rule the executor cannot resolve leaves the value alone: a stat it does not supply (the
// owner's health, which only Rampage's upgrade folding fills in), an operation it does not know,
// or a result that is not a number.
func TestScalingRuleThatCannotApplyLeavesTheValue(t *testing.T) {
	t.Parallel()

	stats := combat.ScalingStats{Power: 600, PlayerLevel: 1}

	for name, rule := range map[string]combat.ScalingRule{
		"missing health": {Stat: "missing_health_fraction", Operation: combat.ScalingOperationAdd, PerPoint: 1},
		"max health":     {Stat: "max_health", Operation: combat.ScalingOperationAdd, PerPoint: 1},
		"unknown stat":   {Stat: "luck", Operation: combat.ScalingOperationAdd, PerPoint: 1},
		"unknown op":     {Stat: combat.ScalingStatPower, Operation: "divide", PerPoint: 1},
		"overflow":       {Stat: combat.ScalingStatPower, Operation: combat.ScalingOperationMultiply, PerPoint: 3e38},
	} {
		got, applied := combat.ApplyScalingRule(5, rule, stats)
		require.False(t, applied, name)
		require.InDelta(t, 5, got, 0, name)
	}

	// Elite kills always resolve, to none: the executor does not count them.
	got, applied := combat.ApplyScalingRule(5, combat.ScalingRule{
		Stat: combat.ScalingStatEliteKills, Operation: combat.ScalingOperationAdd, Baseline: 2, PerPoint: 1,
	}, stats)
	require.True(t, applied)
	require.InDelta(t, 3, got, 0)

	// An operation is matched in any case, with spaces around it.
	got, applied = combat.ApplyScalingRule(5, combat.ScalingRule{
		Stat: " Power ", Operation: " ADD ", Baseline: 500, PerPoint: 0.01,
	}, stats)
	require.True(t, applied)
	require.InDelta(t, 6, got, 1e-5)
}
