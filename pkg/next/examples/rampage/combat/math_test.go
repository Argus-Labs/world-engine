package combat_test

import (
	"math"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/pkg/next/cardinal"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/cardinaltest"
	"github.com/argus-labs/world-engine/pkg/next/examples/rampage/combat"
)

// Hooks arrive through an External signal, so a duration can be anything a float32 can hold. None
// may hang a tick or wrap a deadline round to the past.
func TestDurationsOfAnySizeAreBounded(t *testing.T) {
	t.Parallel()

	inf := float32(math.Inf(1))
	nan := float32(math.NaN())

	for name, sec := range map[string]float32{"+Inf": inf, "NaN": nan, "max float32": math.MaxFloat32, "1e12": 1e12} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			lifetime := combat.BuffLifetimeTicks(sec)
			require.Greater(t, lifetime, cardinal.TickNum(1<<39), "the buff never ends in practice")
			require.Less(t, lifetime, cardinal.TickNum(1<<41), "and its deadline cannot wrap")

			require.Less(t, combat.DelayTicks(sec), cardinal.TickNum(1<<41))
			require.Less(t, cardinal.TickNum(combat.SecondsToTicks(sec)), cardinal.TickNum(1<<41))
		})
	}

	// A hook with such a duration runs through a whole tick: the buff lands and stays.
	w := newCombatWorld(t, combat.Config{})
	target := spawnEnemy(w, "slime", 100, combat.Position{})

	for _, sec := range []float32{inf, nan, math.MaxFloat32} {
		sendHook(w, combat.HookContext{Target: target, Spec: combat.HookSpec{
			Kind: combat.HookApplyBuff, BuffType: combat.BuffTypeMovementSpeed, ModifierAmount: -0.25,
			DurationSec: sec, Tag: "slow",
		}})
		sendHook(w, combat.HookContext{Target: target, Spec: combat.HookSpec{
			Kind: combat.HookApplyStun, DurationSec: sec,
		}})
		sendHook(w, combat.HookContext{Target: target, Spec: combat.HookSpec{
			Kind: combat.HookApplyDamage, Damage: 1, PreExecuteDelaySec: sec,
		}})
	}

	w.TickN(3)

	require.Len(t, buffsOn(w, target), 1, "the slow is on and has not expired")
}

// The exact tick counts the port takes from Rampage's arithmetic.
func TestTickCountsFollowRampage(t *testing.T) {
	t.Parallel()

	// SecondsToTicks rounds down, with at least one tick for a positive duration.
	for sec, want := range map[float32]uint32{0: 0, -1: 0, 0.01: 1, 0.375: 7, 0.425: 8, 1: 20, 1.45: 29, 5: 100} {
		require.Equal(t, want, combat.SecondsToTicks(sec), "SecondsToTicks(%v)", sec)
	}

	// A delayed hook is stamped in whole milliseconds and runs on the first tick at or past it.
	for sec, want := range map[float32]cardinal.TickNum{
		0: 0, -1: 0, 0.001: 1, 0.05: 1, 0.051: 2, 0.1: 2, 0.25: 5, 1: 20, 1.4: 28, 1.42: 29,
	} {
		require.Equal(t, want, combat.DelayTicks(sec), "DelayTicks(%v)", sec)
	}
}

// A delayed hook runs on the first tick at or past its millisecond stamp
// (delayed_event_queue.go:77, :144): 1.42 seconds is 1420 ms, which 28 ticks fall short of.
func TestDelayedHookRunsOnTheFirstTickAtOrPastItsStamp(t *testing.T) {
	w := newCombatWorld(t, combat.Config{})
	caster := spawnPlayer(w, w.Player("caster"), "Caster", 100)
	target := spawnEnemy(w, "slime", 100, combat.Position{})

	sendHook(w, combat.HookContext{
		Caster: caster, Target: target, EntityType: combat.EntityTypeEnemy,
		Spec: combat.HookSpec{Kind: combat.HookApplyDamage, Damage: 30, PreExecuteDelaySec: 1.42},
	})
	w.Tick() // the executor takes the hook and stamps it

	queued := cardinaltest.GetSingleton[combat.DelayedQueue](w).Hooks
	require.Equal(t, 1, queued.Len())
	require.Equal(t, queued.At(0).CreatedAt+29, queued.At(0).ExecuteAt)

	w.TickN(28)
	require.Equal(t, 100, mustGet[combat.Health](t, w, target).HP, "28 ticks on, 1400 ms: short of the stamp")

	w.Tick()
	require.Equal(t, 70, mustGet[combat.Health](t, w, target).HP, "29 ticks on, the hook has run")
}

// The stat baselines are Rampage's (hook_utils.go:35, :43): an owner at 500 deals what the hook
// authors, and the stat term grows from there.
func TestStatBaselinesFollowRampage(t *testing.T) {
	t.Parallel()

	require.InDelta(t, 500, combat.PowerForBaseDamage, 0)
	require.InDelta(t, 500, combat.PotencyForBaseEffect, 0)

	// The rifle hit of the recorded parity runs: damage 16.5, powerModifier 9.75.
	rifle := combat.HookContext{
		Spec: combat.HookSpec{Kind: combat.HookApplyDamage, Damage: 16.5, ModifierAmount: 9.75},
	}

	for power, want := range map[float32]float32{100: 16.5, 500: 16.5, 750: 21.375, 1000: 26.25} {
		_, damage, _ := combat.ResolveHookRawDamageFor(rifle, power, 1)
		require.InDelta(t, want, damage, 1e-4, "at %v power", power)
	}

	// A DoT's potency term reads offensive potency for damage and supportive potency for a heal.
	for name, tc := range map[string]struct {
		stats   combat.Stats
		perTick float32
		want    int
	}{
		"damage at the baseline":  {combat.Stats{OffensivePotency: 500}, 10, 10},
		"damage above it":         {combat.Stats{OffensivePotency: 750}, 10, 12},
		"damage below it":         {combat.Stats{OffensivePotency: 100}, 10, 10},
		"a heal reads supportive": {combat.Stats{OffensivePotency: 5000, SupportivePotency: 1000}, -10, -14},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			w := newCombatWorld(t, combat.Config{})
			caster := spawnPlayer(w, w.Player("caster"), "Caster", 100)
			target := spawnEnemy(w, "slime", 1000, combat.Position{})

			tc.stats.DamageDealtMultiplier = 1
			cardinaltest.Set(w, caster, tc.stats)

			sendHook(w, combat.HookContext{
				Caster: caster, Target: target, EntityType: combat.EntityTypeEnemy,
				Spec: combat.HookSpec{
					Kind: combat.HookApplyDot, Damage: tc.perTick, Potency: 4, DurationSec: 3, TickIntervalSec: 1,
				},
			})
			w.Tick()

			dots := dotsOn(w, target)
			require.Len(t, dots, 1)
			require.Equal(t, tc.want, dots[0].Value.DamagePerTick)
		})
	}
}
