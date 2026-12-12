package combat_test

// Behaviours the parity oracle's second pass found the port to have wrong (parity/DIVERGENCES.md,
// divergences 8 to 16), each pinned here at the line of Rampage it follows. The melee system's own
// are in melee_contact_test.go.

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/pkg/next/cardinal"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/cardinaltest"
	"github.com/argus-labs/world-engine/pkg/next/examples/rampage/combat"
)

// A place whose coordinates no float32 holds: the on-kill hook of the parity run "arsenal" at tick
// 90 was raised at X -1.7147697333069432, which Rampage's hook carries as -1.714769721031189.
func unevenPlace() combat.Position {
	return combat.Position{X: -1.7147697333069432, Y: 20.583591320012328, Altitude: 0.30000000000000004}
}

func spawnConstruct(w *cardinaltest.World, hp int) cardinal.Entity {
	return w.Spawn("world",
		combat.ConstructTag{IsAlive: true},
		combat.Health{HP: hp, MaxHP: hp},
		combat.Stats{},
		combat.Position{},
	)
}

// --- 8: Combat Dungeon damage ---

// hpLost sends one damage in a fresh world and returns what the target lost in the tick.
func hpLost(
	t *testing.T,
	phase combat.GamePhase,
	build func(w *cardinaltest.World) (caster, target cardinal.Entity),
	damage combat.ApplyDamageSignal,
) int {
	t.Helper()

	w := newCombatWorld(t, combat.Config{})
	cardinaltest.SetSingleton(w, phase)

	damage.Caster, damage.Target = build(w)
	before := mustGet[combat.Health](t, w, damage.Target).HP

	cardinaltest.SendSignal(w, damage)
	w.Tick()

	return before - mustGet[combat.Health](t, w, damage.Target).HP
}

// In a Combat Dungeon a player attacks by hand, and what a player deals to an enemy, a boss or a
// construct is doubled (damage_processing.go:50; the factor is combatmovecomp.DamageMultiplier,
// internal/combatmove/components/state.go:23). The rule reads the caster and the target, not the
// hit, so a player's DoT tick is doubled as well; a mob's damage, an ownerless damage and a damage
// to a player are not, and nothing is in another mode.
func TestCombatDungeonDoublesWhatAPlayerDeals(t *testing.T) {
	t.Parallel()

	dungeon := combat.GamePhase{ManualCombat: true}

	type spawner = func(w *cardinaltest.World) cardinal.Entity

	at := combat.Position{X: 3}
	player := func(w *cardinaltest.World) cardinal.Entity { return spawnPlayer(w, w.Player("alice"), "Alice", 1000) }
	mob := func(w *cardinaltest.World) cardinal.Entity { return spawnEnemy(w, "mob", 1000, combat.Position{X: 9}) }
	nobody := func(*cardinaltest.World) cardinal.Entity { return 0 }

	targets := map[string]spawner{
		"an enemy":    func(w *cardinaltest.World) cardinal.Entity { return spawnEnemy(w, "mob", 1000, at) },
		"a boss":      func(w *cardinaltest.World) cardinal.Entity { return spawnBoss(w, "boss", 1000, at) },
		"a construct": func(w *cardinaltest.World) cardinal.Entity { return spawnConstruct(w, 1000) },
		"a player":    func(w *cardinaltest.World) cardinal.Entity { return spawnPlayer(w, w.Player("bob"), "Bob", 1000) },
	}

	for name, target := range targets {
		for casterName, tc := range map[string]struct {
			caster spawner
			factor int
		}{
			"a player": {caster: player, factor: 2},
			"a mob":    {caster: mob, factor: 1},
			"nobody":   {caster: nobody, factor: 1},
		} {
			t.Run(casterName+" hits "+name, func(t *testing.T) {
				t.Parallel()

				build := func(w *cardinaltest.World) (cardinal.Entity, cardinal.Entity) { return tc.caster(w), target(w) }
				hit := combat.ApplyDamageSignal{Damage: 12}

				plain := hpLost(t, combat.GamePhase{}, build, hit)
				require.Equal(t, 12, plain, "outside a Combat Dungeon nothing is doubled")

				want := plain * tc.factor
				if name == "a player" {
					want = plain
				}

				require.Equal(t, want, hpLost(t, dungeon, build, hit))
			})
		}
	}

	t.Run("a player's DoT tick", func(t *testing.T) {
		t.Parallel()

		build := func(w *cardinaltest.World) (cardinal.Entity, cardinal.Entity) { return player(w), mob(w) }
		tick := combat.ApplyDamageSignal{Damage: 7, IsDoT: true}

		require.Equal(t, 7, hpLost(t, combat.GamePhase{}, build, tick))
		require.Equal(t, 14, hpLost(t, dungeon, build, tick))
	})

	// The doubling comes before the wildcards and the critical strike, which multiply what it left
	// (damage_processing.go:52): 12 doubled, by 1.5, is 36.
	t.Run("before the wildcards", func(t *testing.T) {
		t.Parallel()

		build := func(w *cardinaltest.World) (cardinal.Entity, cardinal.Entity) {
			alice := player(w)
			cardinaltest.Set(w, alice, combat.PlayerWildcards{DamageMultiplier: 1.5})

			return alice, mob(w)
		}

		require.Equal(t, 36, hpLost(t, dungeon, build, combat.ApplyDamageSignal{Damage: 12}))
	})
}

// --- 9: delivery kinds ---

// A hook's onlyDamageKind names a delivery kind as Rampage spells it, or "dot"
// (damage_processing.go:813). The port has a SourceKind for each of Rampage's kinds
// (internal/abilities/events/hook_types.go:28), so each is told from the others.
func TestOnlyDamageKindTellsEveryDeliveryKindApart(t *testing.T) {
	t.Parallel()

	kinds := map[string]combat.SourceKind{
		"direct":     combat.SourceKindDirect,
		"projectile": combat.SourceKindProjectile,
		"aoe":        combat.SourceKindAoE,
		"arc":        combat.SourceKindArc,
		"orb":        combat.SourceKindOrb,
		"laser":      combat.SourceKindLaser,
	}

	for gate := range kinds {
		for name, kind := range kinds {
			hit := combat.ApplyDamageSignal{SourceKind: kind}
			assert.Equal(t, gate == name, combat.DamageKindAllows(gate, hit),
				"gate %q, a hit delivered as %q", gate, name)
		}

		assert.False(t, combat.DamageKindAllows(gate, combat.ApplyDamageSignal{}), "gate %q, a hit of no kind", gate)
		assert.False(t, combat.DamageKindAllows(gate, combat.ApplyDamageSignal{SourceKind: kinds[gate], IsDoT: true}),
			"gate %q, a DoT tick", gate)
	}

	// There is no melee kind: a gate that names one matches no hit.
	for name, kind := range kinds {
		assert.False(t, combat.DamageKindAllows("melee", combat.ApplyDamageSignal{SourceKind: kind}), name)
	}
}

// --- 10: the target's place is float32 ---

// The hooks a kill and a critical strike raise carry the target's place narrowed to float32, all
// three coordinates (damage_processing.go:196 for a kill, and critTargetPosition, :844).
func TestKillAndCritHooksCarryTheTargetsPlaceAsFloat32(t *testing.T) {
	t.Parallel()

	place := unevenPlace()
	want := combat.TargetPoint{X: float32(place.X), Y: float32(place.Y), Altitude: float32(place.Altitude)}

	require.Equal(t, want, combat.TargetPointOf(place))
	require.NotEqual(t, place.X, float64(want.X), "the place is one a float32 does not hold")
	require.InDelta(t, -1.714769721031189, float64(want.X), 0, "Rampage's value at tick 90 of the run \"arsenal\"")

	follow := combat.HookSpec{Kind: combat.HookSpawnVFX, Tag: "burst"}

	for name, tc := range map[string]struct {
		kit     combat.AbilityKit
		crit    combat.CritConfig
		trigger combat.TriggerType
	}{
		"a kill": {
			kit:     combat.AbilityKit{AbilityID: "reaper", OnKill: cardinal.ListOf(follow)},
			trigger: combat.TriggerOnKill,
		},
		"a critical strike": {
			kit:     combat.AbilityKit{AbilityID: "reaper", OnCrit: cardinal.ListOf(follow)},
			crit:    combat.CritConfig{Chance: 1, Multiplier: 2},
			trigger: combat.TriggerOnCrit,
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			w := newCombatWorld(t, combat.Config{})
			alice := spawnPlayer(w, w.Player("alice"), "Alice", 100)
			mob := spawnEnemy(w, "mob", 10, place)

			cardinaltest.SendSignal(w, combat.ApplyDamageSignal{
				Target: mob, Caster: alice, Damage: 500, Kit: tc.kit, HasKit: true, Crit: tc.crit,
			})
			w.Tick()

			queued := cardinaltest.GetSingleton[combat.DelayedQueue](w)
			require.Equal(t, 1, queued.Hooks.Len())

			ctx := queued.Hooks.At(0).Context
			require.Equal(t, tc.trigger, ctx.Trigger)
			require.Equal(t, want, ctx.TargetPos)
		})
	}
}

// --- 12: a launched AoE is not delayed ---

// The executor puts a hook with a pre-execute delay on the delayed queue, except a spawn-AoE hook
// that has a launch effect: that one it dispatches at once, and the AoE system plays the launch and
// lands the blast after the delay itself (scheduleIfDelayed, hook_executor_system.go:145). The hook
// is the Seeker Missile's of the parity run "arsenal", tick 39.
func TestExecutorDoesNotDelayAnAoEWithALaunchEffect(t *testing.T) {
	t.Parallel()

	missile := combat.HookSpec{
		Kind: combat.HookSpawnAoE, Tag: "seeker_missile_cluster", PreExecuteDelaySec: 1.125,
		LaunchVFXID: "seeker_missile",
	}

	unlaunched := missile
	unlaunched.LaunchVFXID = ""

	shake := missile
	shake.Kind = combat.HookCameraShake

	instant := missile
	instant.PreExecuteDelaySec = 0

	for name, tc := range map[string]struct {
		spec    combat.HookSpec
		delayed bool
	}{
		"an AoE with a launch effect":     {spec: missile, delayed: false},
		"an AoE with none":                {spec: unlaunched, delayed: true},
		"another hook with the parameter": {spec: shake, delayed: true},
		"an AoE with no delay":            {spec: instant, delayed: false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			w := newCombatWorld(t, combat.Config{})
			alice := spawnPlayer(w, w.Player("alice"), "Alice", 100)

			sendHook(w, combat.HookContext{Caster: alice, AbilityID: "seeker_missile", Spec: tc.spec})
			w.Tick()

			dispatched := cardinaltest.Signals[combat.DispatchedHookSignal](w)
			queued := cardinaltest.GetSingleton[combat.DelayedQueue](w)

			if tc.delayed {
				require.Empty(t, dispatched)
				require.Equal(t, 1, queued.Hooks.Len())
				require.Equal(t, w.TickNum()+combat.DelayTicks(1.125), queued.Hooks.At(0).ExecuteAt)

				return
			}

			require.Len(t, dispatched, 1)
			require.True(t, sameSpec(tc.spec, dispatched[0].Context.Spec))
			require.Zero(t, queued.Hooks.Len())
		})
	}
}

// --- 14: a tagged DoT's effect ID ---

// A DoT with a tag is named to clients by the tag alone, when it is applied and when it is removed;
// a DoT without one by its status kind and its entity (DoTEffectID, system/dot_status_effect.go:19).
// The burn is the Flame Spitter's of the parity run "arsenal", tick 242.
func TestTaggedDoTIsNamedByItsTagAlone(t *testing.T) {
	t.Parallel()

	const dot cardinal.Entity = 94

	require.Equal(t, "flame_spitter_dot_tag", combat.DoTEffectID("flame_spitter_dot_tag", "burning", dot))
	require.Equal(t, "burning_94", combat.DoTEffectID("", "burning", dot))

	for name, tag := range map[string]string{"tagged": "flame_spitter_dot_tag", "untagged": ""} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			w := newCombatWorld(t, combat.Config{})
			alice := spawnPlayer(w, w.Player("alice"), "Alice", 100)
			mob := spawnEnemy(w, "mob", 500, combat.Position{X: 2})

			burn := combat.HookSpec{
				Kind: combat.HookApplyDot, Damage: 3, DurationSec: 0.25, TickIntervalSec: 0.1,
				Tag: tag, StatusKind: combat.StatusKindBurning,
			}

			sendHook(w, combat.HookContext{Caster: alice, Target: mob, AbilityID: "flame_spitter", Spec: burn})
			w.Tick()

			burns := dotsOn(w, mob)
			require.Len(t, burns, 1)

			want := tag
			if tag == "" {
				want = fmt.Sprintf("burning_%d", uint64(burns[0].Entity))
			}

			applied := cardinaltest.Events[combat.StatusEffectApplied](w)
			require.Len(t, applied, 1)
			require.Equal(t, want, applied[0].EffectID)

			// The burn runs out, and its removal goes out under the same ID.
			var removed []combat.StatusEffectRemoved

			for range 10 {
				w.Tick()

				removed = append(removed, cardinaltest.Events[combat.StatusEffectRemoved](w)...)
			}

			require.Len(t, removed, 1)
			require.Equal(t, want, removed[0].EffectID)
		})
	}
}

// --- 15 and 16: the exploding mob ---

const (
	bomberType  = "exploding_mob"
	bomberBlast = "exploding_mob_blast"
	bomberFuse  = "exploding_mob_fuse"
)

func newBomberWorld(t *testing.T, blast combat.AbilityKit) *cardinaltest.World {
	t.Helper()

	return newCombatWorld(t, combat.Config{
		BlastMobTypes:  map[string]string{bomberType: bomberBlast},
		BlastAbilities: map[string]combat.AbilityKit{bomberBlast: blast},
	})
}

func spawnBomber(w *cardinaltest.World, fuseTicks cardinal.TickNum) cardinal.Entity {
	return w.Spawn("world",
		combat.EnemyTag{Type: bomberType},
		combat.EnemyStats{PierceValue: 1},
		combat.MobAbilityState{CastLockDurationTicks: fuseTicks},
		combat.Health{HP: 50, MaxHP: 50},
		combat.Position{X: 2},
	)
}

// The blast of an exploding mob is queued with the place of the death and the blast ability and
// nothing else: no caster, no target and no trigger (buildDetonationHookContext,
// internal/enemies/systems/enemy_explosion.go:181). The place is the death's as the caster's
// position and, narrowed to float32, as the target's (:189). With no trigger, a blast hook gated to
// one does not pass the executor.
func TestDeathBlastHooksCarryNoTrigger(t *testing.T) {
	t.Parallel()

	plain := combat.HookSpec{Kind: combat.HookSpawnAoE, Tag: "blast"}
	gated := combat.HookSpec{Kind: combat.HookSpawnVFX, Tag: "on_hit_only", OnlyTriggerType: combat.TriggerOnHit}
	blast := combat.AbilityKit{AbilityID: bomberBlast, OnCast: cardinal.ListOf(plain, gated)}

	w := newBomberWorld(t, blast)
	place := unevenPlace()

	cardinaltest.SendSignal(w, combat.EnemyDeathSignal{Enemy: 7 << 32, EnemyType: bomberType, Pos: place})
	cardinaltest.RunSystem[combat.MobDeathExplosionSystem](w)

	queued := cardinaltest.GetSingleton[combat.DelayedQueue](w)
	require.Equal(t, 2, queued.Hooks.Len())

	for i, spec := range []combat.HookSpec{plain, gated} {
		ctx := queued.Hooks.At(i).Context
		require.Empty(t, ctx.Trigger, "hook %d", i)
		require.Empty(t, ctx.EntityType, "hook %d", i)
		require.True(t, ctx.Caster.IsZero() && ctx.Target.IsZero(), "hook %d", i)
		require.Equal(t, place, ctx.CasterPos)
		require.Equal(t, combat.TargetPointOf(place), ctx.TargetPos)
		require.Equal(t, bomberBlast, ctx.AbilityID)
		require.True(t, sameSpec(spec, ctx.Spec))
	}

	// The next tick the queue releases both, and the executor drops the one gated to on_hit.
	w.Tick()

	dispatched := cardinaltest.Signals[combat.DispatchedHookSignal](w)
	require.Len(t, dispatched, 1)
	require.True(t, sameSpec(plain, dispatched[0].Context.Spec))
}

// A killing blow on an exploding mob lights its fuse the way the mob's own trigger does: the mob's
// fuse ability is started, which is what shows a client the countdown, and the cast lock is stamped
// (LightFuseOnLethalDamage, internal/enemies/systems/enemy_death_fuse.go:64 and :71). An ability
// that is idle or awaits a command, and is not cooling down, starts targeting; one that is under
// way or cooling down is left alone (triggerMobAbilityByOwner, mob_ability.go:471). The lock is
// stamped either way, so the mob always goes off.
func TestKillingBlowStartsTheFuseAbility(t *testing.T) {
	t.Parallel()

	const fuseTicks = 30

	cooling := combat.AbilityRuntime{Phase: combat.AbilityPhaseIdle, CooldownStarted: true, CooldownRemaining: 1.5}
	waiting := combat.AbilityRuntime{Phase: combat.AbilityPhaseAwaitingCommand, HasTarget: true}
	started := combat.AbilityRuntime{Phase: combat.AbilityPhaseTargeting}

	for name, tc := range map[string]struct {
		fuse combat.AbilityRuntime
		want combat.AbilityRuntime
	}{
		"idle":               {fuse: combat.AbilityRuntime{Phase: combat.AbilityPhaseIdle, HasTarget: true}, want: started},
		"awaiting a command": {fuse: waiting, want: started},
		"idle, its cooldown started and run out": {
			fuse: combat.AbilityRuntime{Phase: combat.AbilityPhaseIdle, CooldownStarted: true},
			want: combat.AbilityRuntime{Phase: combat.AbilityPhaseTargeting, CooldownStarted: true},
		},
		"idle and cooling down": {fuse: cooling, want: cooling},
		"already targeting": {
			fuse: combat.AbilityRuntime{Phase: combat.AbilityPhaseTargeting, HasTarget: true},
			want: combat.AbilityRuntime{Phase: combat.AbilityPhaseTargeting, HasTarget: true},
		},
		"casting": {
			fuse: combat.AbilityRuntime{Phase: combat.AbilityPhaseCasting, HasTarget: true},
			want: combat.AbilityRuntime{Phase: combat.AbilityPhaseCasting, HasTarget: true},
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			w := newBomberWorld(t, combat.AbilityKit{AbilityID: bomberBlast})
			alice := spawnPlayer(w, w.Player("alice"), "Alice", 100)
			bomber := spawnBomber(w, fuseTicks)

			// The mob's other ability is not the fuse, and is left as it is.
			bite := spawnAbility(w, bomber, combat.AbilityKit{AbilityID: "mob_bite"}, waiting)
			fuse := spawnAbility(w, bomber, combat.AbilityKit{AbilityID: bomberFuse}, tc.fuse)

			cardinaltest.SendSignal(w, combat.ApplyDamageSignal{Target: bomber, Caster: alice, Damage: 999})
			cardinaltest.RunSystem[combat.DamageProcessingSystem](w)

			lit := w.TickNum()

			require.Equal(t, 1, mustGet[combat.Health](t, w, bomber).HP, "the blow lights the fuse, it does not kill")
			require.Equal(t, lit+fuseTicks, mustGet[combat.MobAbilityState](t, w, bomber).CastLockUntilTick)

			want := tc.want
			want.OwnerEntity = bomber
			require.Equal(t, want, mustGet[combat.AbilityRuntime](t, w, fuse))

			untouched := waiting
			untouched.OwnerEntity = bomber
			require.Equal(t, untouched, mustGet[combat.AbilityRuntime](t, w, bite))

			// A blow that lands while the fuse burns is absorbed: the ability is not started again
			// and the lock is not stamped again (enemy_death_fuse.go:59).
			cardinaltest.Set(w, fuse, waiting)
			cardinaltest.SendSignal(w, combat.ApplyDamageSignal{Target: bomber, Caster: alice, Damage: 999})
			cardinaltest.RunSystem[combat.DamageProcessingSystem](w)

			require.Equal(t, 1, mustGet[combat.Health](t, w, bomber).HP)
			require.Equal(t, lit+fuseTicks, mustGet[combat.MobAbilityState](t, w, bomber).CastLockUntilTick)
			require.Equal(t, combat.AbilityPhaseAwaitingCommand, mustGet[combat.AbilityRuntime](t, w, fuse).Phase)
		})
	}

	// A mob with no fuse ability to start still goes off: the lock is stamped all the same
	// (enemy_death_fuse.go:62).
	t.Run("no fuse ability", func(t *testing.T) {
		t.Parallel()

		w := newBomberWorld(t, combat.AbilityKit{AbilityID: bomberBlast})
		alice := spawnPlayer(w, w.Player("alice"), "Alice", 100)
		bomber := spawnBomber(w, fuseTicks)

		cardinaltest.SendSignal(w, combat.ApplyDamageSignal{Target: bomber, Caster: alice, Damage: 999})
		cardinaltest.RunSystem[combat.DamageProcessingSystem](w)

		require.Equal(t, 1, mustGet[combat.Health](t, w, bomber).HP)
		require.Equal(t, w.TickNum()+fuseTicks, mustGet[combat.MobAbilityState](t, w, bomber).CastLockUntilTick)
	})

	// The lock is the tick of the blow plus the mob's own fuse length, whatever that is: a mob with
	// none is locked until the tick it was struck, and goes off the next time the fuse system looks
	// (enemy_death_fuse.go:71). The port used to make up a fuse of one second for it.
	t.Run("a fuse of no length", func(t *testing.T) {
		t.Parallel()

		w := newBomberWorld(t, combat.AbilityKit{AbilityID: bomberBlast})
		alice := spawnPlayer(w, w.Player("alice"), "Alice", 100)
		bomber := spawnBomber(w, 0)

		cardinaltest.SendSignal(w, combat.ApplyDamageSignal{Target: bomber, Caster: alice, Damage: 999})
		w.Tick()

		require.Equal(t, w.TickNum(), mustGet[combat.MobAbilityState](t, w, bomber).CastLockUntilTick)
		require.True(t, w.Alive(bomber))

		w.Tick()
		require.False(t, w.Alive(bomber), "the fuse system finds the lock run out and the mob goes off")
	})
}

// --- 17, found once melee hit along a thrust: the source ability of a damage ---

// An apply-damage hook may name the ability its damage is attributed to; without the name it is the
// hook's own ability (apply_damage_hook_system.go:90, the sourceAbilityId parameter). Each move of
// a manual weapon is an ability of its own and names the weapon: in the parity run "dungeon" the
// spear's jab, manual_spear_jab, deals its damage as manual_spear.
func TestApplyDamageHookNamesItsSourceAbility(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		named string
		want  string
	}{
		"a hook that names its source": {named: "manual_spear", want: "manual_spear"},
		"a hook that names none":       {named: "", want: "manual_spear_jab"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			w := newCombatWorld(t, combat.Config{})
			alice := spawnPlayer(w, w.Player("alice"), "Alice", 100)
			mob := spawnEnemy(w, "mob", 500, combat.Position{X: 2})

			sendHook(w, combat.HookContext{
				Caster: alice, Target: mob, AbilityID: "manual_spear_jab", EntityType: combat.EntityTypeEnemy,
				Spec: combat.HookSpec{Kind: combat.HookApplyDamage, Damage: 9, SourceAbilityID: tc.named},
			})
			w.Tick()

			damages := cardinaltest.Signals[combat.ApplyDamageSignal](w)
			require.Len(t, damages, 1)
			require.Equal(t, tc.want, damages[0].SourceAbilityID)

			applied := cardinaltest.Signals[combat.DamageAppliedSignal](w)
			require.Len(t, applied, 1)
			require.Equal(t, tc.want, applied[0].SourceAbilityID)
		})
	}
}
