package combat_test

import (
	"fmt"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/pkg/next/cardinal"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/cardinaltest"
	"github.com/argus-labs/world-engine/pkg/next/examples/rampage/combat"
)

type stubPhysics struct {
	hits    []cardinal.Entity
	blocked bool
}

func (p *stubPhysics) OverlapAABB(_, _, _, _ float64) []cardinal.Entity {
	return p.hits
}

func (p *stubPhysics) WallBlocksLOS(_, _, _, _ float64) bool {
	return p.blocked
}

func newCombatWorld(t *testing.T, cfg combat.Config) *cardinaltest.World {
	t.Helper()

	return cardinaltest.New(t, combat.Module(cfg), combat.ProjectileStub())
}

func spawnPlayer(w *cardinaltest.World, owner cardinal.Identity, nick string, hp int) cardinal.Entity {
	return w.Spawn(owner,
		combat.PlayerTag{Owner: owner, Nickname: nick},
		combat.Health{HP: hp, MaxHP: hp, BaseMaxHP: hp},
		combat.Position{X: 0, Y: 0},
		combat.Velocity{},
		combat.Metric{},
		combat.Stats{Power: 100, OffensivePotency: 100, SupportivePotency: 100, DamageDealtMultiplier: 1},
	)
}

func spawnEnemy(w *cardinaltest.World, mobType string, hp int, pos combat.Position) cardinal.Entity {
	return w.Spawn("world",
		combat.EnemyTag{Type: mobType},
		combat.EnemyStats{ContactDamage: 10, PierceValue: 1, BodyRadius: 0.5},
		combat.Health{HP: hp, MaxHP: hp, BaseMaxHP: hp},
		pos,
	)
}

func TestRendOutboundMarkAndReturnDetonationEcho(t *testing.T) {
	w := newCombatWorld(t, combat.Config{})
	alice := w.Player("alice")
	player := spawnPlayer(w, alice, "Alice", 100)
	mob := spawnEnemy(w, "slime", 200, combat.Position{X: 3, Y: 0})

	kit := combat.AbilityKit{
		AbilityID: "windbiter",
		OnProjectileHit: cardinal.ListOf(
			combat.HookSpec{Kind: combat.HookRend, DurationSec: 2.0, ReturnMarkAmplifier: 2.0},
			combat.HookSpec{Kind: combat.HookApplyDamage, Damage: 25, Tag: "windbiter"},
		),
	}

	// Tick 1: outbound hit marks the mob and deals 25 damage.
	for spec := range kit.OnProjectileHit.Values() {
		cardinaltest.SendSignal(w, combat.ExecuteHookSignal{
			Context: combat.HookContext{
				Caster: player, Target: mob, AbilityID: kit.AbilityID,
				Kit: kit, HasKit: true, Spec: spec,
				EntityType: combat.EntityTypeEnemy, SourceKind: combat.SourceKindProjectile,
				IsReturning: false,
			},
		})
	}

	w.Tick()

	hp, ok := cardinaltest.Get[combat.Health](w, mob)
	require.True(t, ok)
	assert.Equal(t, 175, hp.HP)

	mark, hasMark := cardinaltest.Get[combat.RendMark](w, mob)
	require.True(t, hasMark)
	assert.Equal(t, cardinal.TickNum(41), mark.UntilTick)

	// Pause for 5 ticks: mark deadline shifts forward 5 ticks so pause does not eat its TTL.
	cardinaltest.SetSingleton(w, combat.GamePhase{Paused: true})
	w.TickN(5)
	cardinaltest.SetSingleton(w, combat.GamePhase{Paused: false})

	markAfterPause, _ := cardinaltest.Get[combat.RendMark](w, mob)
	assert.Equal(t, cardinal.TickNum(46), markAfterPause.UntilTick)

	// Return pass: hits for 25 immediately and queues a 1x echo (amplifier 2.0 - 1) onto DelayedQueue.
	for spec := range kit.OnProjectileHit.Values() {
		cardinaltest.SendSignal(w, combat.ExecuteHookSignal{
			Context: combat.HookContext{
				Caster: player, Target: mob, AbilityID: kit.AbilityID,
				Kit: kit, HasKit: true, Spec: spec,
				EntityType: combat.EntityTypeEnemy, SourceKind: combat.SourceKindProjectile,
				IsReturning: true,
			},
		})
	}

	w.Tick()

	_, stillMarked := cardinaltest.Get[combat.RendMark](w, mob)
	assert.False(t, stillMarked, "return hit consumes RendMark")

	hpAfterReturn, _ := cardinaltest.Get[combat.Health](w, mob)
	assert.Equal(t, 150, hpAfterReturn.HP)

	// Next tick: delayed echo fires for the extra 25 damage (total 50 = 2x return hit).
	w.Tick()

	hpAfterEcho, _ := cardinaltest.Get[combat.Health](w, mob)
	assert.Equal(t, 125, hpAfterEcho.HP)
}

func TestCriticalStrikeTiersWildcardsAndBossResistance(t *testing.T) {
	w := newCombatWorld(t, combat.Config{})
	alice := w.Player("alice")
	player := spawnPlayer(w, alice, "Alice", 100)
	cardinaltest.Set(w, player, combat.PlayerWildcards{
		DamageMultiplier:           1.2,  // +20% all
		ProjectileDamageMultiplier: 1.25, // +25% projectile -> 1.5x total
		CritDamageBonus:            0.5,  // additive +0.5 on crit multiplier (1.5 -> 2.0)
		NonCritDamageMultiplier:    0.5,  // ignored because hit crits
	})

	boss := w.Spawn("world",
		combat.EnemyTag{Type: "lava_wyrm", IsBoss: true},
		combat.BossMetadata{BossID: "lava_wyrm", DefenseMultiplier: 20, Featured: true}, // 20% resistance
		combat.Health{HP: 1000, MaxHP: 1000},
		combat.Position{X: 10, Y: 0},
	)

	// 200% crit chance -> 2 guaranteed additive tiers:
	// base 20 * 1.5 (wildcards) = 30
	// crit mult = 1.5 + 0.5 = 2.0; 2 tiers additive = 1 + 2*(2.0-1) = 3.0x -> 90
	// boss 20% resistance -> 90 * 0.8 = 72
	cardinaltest.SendSignal(w, combat.ApplyDamageSignal{
		Target:          boss,
		Caster:          player,
		Damage:          20,
		EntityType:      combat.EntityTypeEnemy, // BossMetadata must promote "enemy" -> "boss"
		SourceAbilityID: "firebolt",
		SourceKind:      combat.SourceKindProjectile,
		Crit:            combat.CritConfig{Chance: 2.0, Multiplier: 1.5},
	})
	w.Tick()

	hp, ok := cardinaltest.Get[combat.Health](w, boss)
	require.True(t, ok)
	assert.Equal(t, 928, hp.HP)

	dmgEvts := cardinaltest.Events[combat.DamageApplied](w)
	require.Len(t, dmgEvts, 1)
	assert.Equal(t, 72, dmgEvts[0].Damage)
	assert.True(t, dmgEvts[0].IsCrit)

	metrics, _ := cardinaltest.Get[combat.Metric](w, player)
	assert.Equal(t, 72, metrics.DamageDealt)
	assert.Equal(t, 72, metrics.BossDamageDealt)
}

func TestPlayerDamageGatesShieldHealAndDownedFlow(t *testing.T) {
	w := newCombatWorld(t, combat.Config{BleedoutDurations: []float64{30, 20, 10}})
	alice := w.Player("alice")
	player := spawnPlayer(w, alice, "Alice", 100)
	mob := spawnEnemy(w, "brute", 100, combat.Position{X: 1, Y: 0})

	// 1. Timed i-frames block damage, but heals STILL pass through!
	cardinaltest.Set(w, player, combat.Health{HP: 60, MaxHP: 100, BaseMaxHP: 100})
	cardinaltest.Set(w, player, combat.Invulnerable{Source: combat.InvulnerableSourceRevive, ExpiresAtTick: 3})

	cardinaltest.SendSignal(w, combat.ApplyDamageSignal{Target: player, Caster: mob, Damage: 40})
	cardinaltest.SendSignal(w, combat.ApplyDamageSignal{Target: player, Caster: player, Damage: -15})
	w.Tick() // tick 1

	hp, _ := cardinaltest.Get[combat.Health](w, player)
	assert.Equal(t, 75, hp.HP, "invulnerability blocks damage but allows heals")

	// 2. Pause preserves i-frames, then expiry hands off to active dash, then clears cleanly.
	cardinaltest.SetSingleton(w, combat.GamePhase{Paused: true})
	w.Tick() // tick 2 paused -> ExpiresAtTick bumps 3 -> 4
	cardinaltest.SetSingleton(w, combat.GamePhase{Paused: false})

	iv, ok := cardinaltest.Get[combat.Invulnerable](w, player)
	require.True(t, ok)
	assert.Equal(t, cardinal.TickNum(4), iv.ExpiresAtTick)

	w.TickN(2) // ticks 3, 4 -> i-frames expire at tick 4
	_, stillInvuln := cardinaltest.Get[combat.Invulnerable](w, player)
	assert.False(t, stillInvuln)

	// 3. Pet shield absorbs part of incoming damage and breaks; remainder downs the player.
	cardinaltest.Set(w, player, combat.PetShield{
		Active: true, VisualPetID: "aegis", RemainingAbsorb: 30, MaxAbsorb: 30,
	})
	cardinaltest.SendSignal(w, combat.ApplyDamageSignal{Target: player, Caster: mob, Damage: 110})
	w.Tick()

	// Shield absorbed 30, remaining 80 > 75 HP -> player downed (NOT destroyed!).
	assert.True(t, w.Alive(player))

	hpAfter, _ := cardinaltest.Get[combat.Health](w, player)
	assert.Equal(t, 0, hpAfter.HP)

	downed, ok := cardinaltest.Get[combat.DownedState](w, player)
	require.True(t, ok)
	assert.True(t, downed.IsDowned)
	assert.Equal(t, 1, downed.ConsecutiveDownedCount)
	assert.InDelta(t, 30.0, downed.BleedoutDuration, 1e-9)

	shieldEvts := cardinaltest.Events[combat.ShieldStateChanged](w)
	require.Len(t, shieldEvts, 1)
	assert.False(t, shieldEvts[0].Active)

	downedEvts := cardinaltest.Events[combat.PlayerDowned](w)
	require.Len(t, downedEvts, 1)
	assert.Equal(t, player, downedEvts[0].Player)

	hpUpdates := cardinaltest.Events[combat.HealthUpdate](w)
	require.Len(t, hpUpdates, 1)
	assert.Equal(t, "downed", hpUpdates[0].Reason)
	// The first health update of tick 5.
	assert.Equal(t, fmt.Sprintf("hp_%d_%d_%d", 5, 1, uint64(player)), hpUpdates[0].EventID)
}

func TestExplodingMobLethalFuseDeferralAndDetonation(t *testing.T) {
	blastKit := combat.AbilityKit{
		AbilityID: "exploding_mob_blast",
		OnCast: cardinal.ListOf(
			combat.HookSpec{Kind: combat.HookApplyDamage, Damage: 40, Tag: "blast"},
		),
	}
	w := newCombatWorld(t, combat.Config{
		BlastMobTypes:  map[string]string{"exploding_mob": "exploding_mob_blast"},
		BlastAbilities: map[string]combat.AbilityKit{"exploding_mob_blast": blastKit},
	})
	alice := w.Player("alice")
	player := spawnPlayer(w, alice, "Alice", 100)
	bomber := w.Spawn("world",
		combat.EnemyTag{Type: "exploding_mob"},
		combat.EnemyStats{ContactDamage: 5},
		combat.MobAbilityState{CastLockDurationTicks: 3},
		combat.Health{HP: 50, MaxHP: 50},
		combat.Position{X: 2, Y: 0},
	)

	// Lethal hit lights the fuse instead of killing the mob; HP stays at 1.
	cardinaltest.SendSignal(w, combat.ApplyDamageSignal{Target: bomber, Caster: player, Damage: 999})
	w.Tick() // tick 1 -> fuse burns until tick 4

	assert.True(t, w.Alive(bomber))
	hp, _ := cardinaltest.Get[combat.Health](w, bomber)
	assert.Equal(t, 1, hp.HP)

	// Additional lethal blow while fuse is burning is absorbed.
	cardinaltest.SendSignal(w, combat.ApplyDamageSignal{Target: bomber, Caster: player, Damage: 999})
	w.Tick() // tick 2
	assert.True(t, w.Alive(bomber))

	w.Tick() // tick 3
	assert.True(t, w.Alive(bomber))

	// Tick 4: MobFuseDetonationSystem zeroes HP, emits EnemyDeathSignal, schedules blast + delayed death,
	// and EnemyCleanupSystem destroys bomber in the same tick.
	w.Tick()
	assert.False(t, w.Alive(bomber))

	// Tick 5: Delayed EnemyDeath client event fires after its 1-tick anchor delay.
	w.Tick()
	deaths := cardinaltest.Events[combat.EnemyDeath](w)
	require.Len(t, deaths, 1)
	assert.Equal(t, bomber, deaths[0].Enemy)
}

func TestDoTStackVsRefreshPauseFreezeAndOrphanCleanup(t *testing.T) {
	w := newCombatWorld(t, combat.Config{})
	alice, bob := w.Player("alice"), w.Player("bob")
	p1 := spawnPlayer(w, alice, "Alice", 100)
	p2 := spawnPlayer(w, bob, "Bob", 100)
	mob := spawnEnemy(w, "goblin", 200, combat.Position{X: 1, Y: 1})

	// Apply two refresh-tagged burns from p1 in the SAME tick + one from p2.
	// p1's second application must refresh p1's first (not stack!), while p2 gets its own DoT.
	burnSpec := combat.HookSpec{
		Kind:            combat.HookApplyDot,
		Damage:          10,
		DurationSec:     0.25, // 5 ticks
		TickIntervalSec: 0.1,  // 2 ticks
		Tag:             "burn",
		StackBehavior:   combat.StackBehaviorRefresh,
		StatusKind:      combat.StatusKindBurning,
	}

	cardinaltest.SendSignal(w, combat.ExecuteHookSignal{
		Context: combat.HookContext{Caster: p1, Target: mob, AbilityID: "fire", Spec: burnSpec},
	})
	cardinaltest.SendSignal(w, combat.ExecuteHookSignal{
		Context: combat.HookContext{Caster: p1, Target: mob, AbilityID: "fire", Spec: burnSpec},
	})
	cardinaltest.SendSignal(w, combat.ExecuteHookSignal{
		Context: combat.HookContext{Caster: p2, Target: mob, AbilityID: "fire", Spec: burnSpec},
	})
	w.Tick() // tick 1: creates 2 DoTs (1 for p1 refreshed in-place, 1 for p2)

	// Tick 2: both DoTs tick immediately (2 * 10 = 20 damage).
	w.Tick()
	hp, _ := cardinaltest.Get[combat.Health](w, mob)
	assert.Equal(t, 180, hp.HP, "same-tick refresh from p1 must not stack; p1 + p2 = 2 DoTs = 20 dmg")

	// Pause freezes DoT ticks.
	cardinaltest.SetSingleton(w, combat.GamePhase{Paused: true})
	w.TickN(4)
	cardinaltest.SetSingleton(w, combat.GamePhase{Paused: false})

	hpPaused, _ := cardinaltest.Get[combat.Health](w, mob)
	assert.Equal(t, 180, hpPaused.HP)

	// Both DoTs are child entities of the mob, in the order they were applied.
	dots := w.Children(mob)
	require.Len(t, dots, 2)

	first, _ := cardinaltest.Get[combat.DoT](w, dots[0])
	second, _ := cardinaltest.Get[combat.DoT](w, dots[1])

	assert.Equal(t, p1, first.Source)
	assert.Equal(t, p2, second.Source)

	// Destroying the mob takes its DoTs with it at once: there is no orphan left for a later tick
	// to find, and so no status removal is broadcast for an entity that no longer exists.
	w.Destroy(mob)
	assert.False(t, w.Alive(dots[0]))
	assert.False(t, w.Alive(dots[1]))

	w.Tick()
	assert.Empty(t, cardinaltest.Events[combat.StatusEffectRemoved](w))

	// A hook that arrives for the dead mob still creates its DoT, as Rampage does: a root entity,
	// since there is no parent to hang it on. Two same-tick refreshes from p1 are still one DoT.
	for range 2 {
		cardinaltest.SendSignal(w, combat.ExecuteHookSignal{
			Context: combat.HookContext{Caster: p1, Target: mob, AbilityID: "fire", Spec: burnSpec},
		})
	}

	w.Tick()

	applied := cardinaltest.Events[combat.StatusEffectApplied](w)
	require.Len(t, applied, 2)
	assert.Equal(t, applied[0].EffectID, applied[1].EffectID, "the second hook refreshed the first one's DoT")

	// The next tick DoTTickSystem sees the target has no Health, and DotRemovalSystem removes it.
	w.Tick()

	removed := cardinaltest.Events[combat.StatusEffectRemoved](w)
	require.Len(t, removed, 1)
	assert.Equal(t, applied[0].EffectID, removed[0].EffectID)
	assert.Equal(t, uint64(0), w.Shard().DroppedWrites(), "nothing was spawned under the dead mob")
}

func TestStacksThresholdConsumeSlowAndExpiry(t *testing.T) {
	w := newCombatWorld(t, combat.Config{})
	alice := w.Player("alice")
	p1 := spawnPlayer(w, alice, "Alice", 100)
	mob := spawnEnemy(w, "ogre", 500, combat.Position{X: 2, Y: 0})

	kit := combat.AbilityKit{
		AbilityID: "conductive",
		OnStackThreshold: cardinal.ListOf(
			combat.HookSpec{Kind: combat.HookApplyDamage, StackKey: "conductive", Damage: 60, Tag: "shock"},
		),
	}

	stackSpec := combat.HookSpec{
		Kind:               combat.HookApplyStacks,
		StackKey:           "conductive",
		StackCount:         2,
		MaxStacks:          10,
		DurationSec:        1.0,
		StackThreshold:     3,
		ConsumeOnThreshold: true,
		SlowPerStep:        0.2,
		SlowStepSize:       1,
	}

	// Apply 2 stacks -> no threshold yet; SlowMultiplier = 0.8^2 = 0.64.
	cardinaltest.SendSignal(w, combat.ExecuteHookSignal{
		Context: combat.HookContext{
			Caster:    p1,
			Target:    mob,
			AbilityID: kit.AbilityID,
			Kit:       kit,
			HasKit:    true,
			Spec:      stackSpec,
		},
	})
	w.Tick()

	st, ok := cardinaltest.Get[combat.StackState](w, mob)
	require.True(t, ok)
	assert.Equal(t, 2, st.Live("conductive", 0, w.TickNum()))
	assert.InDelta(t, 0.64, st.SlowMultiplier(w.TickNum()), 1e-6)

	// Apply 2 more -> reaches 4 >= threshold 3 -> consumes stack and schedules 60-dmg payoff for next tick.
	cardinaltest.SendSignal(w, combat.ExecuteHookSignal{
		Context: combat.HookContext{
			Caster:    p1,
			Target:    mob,
			AbilityID: kit.AbilityID,
			Kit:       kit,
			HasKit:    true,
			Spec:      stackSpec,
		},
	})
	w.Tick()

	_, stillHasRow := cardinaltest.Get[combat.StackState](w, mob)
	assert.False(t, stillHasRow, "empty StackState row should be deleted sparsely")

	// Next tick: payoff executes for 60 damage.
	w.Tick()
	hp, _ := cardinaltest.Get[combat.Health](w, mob)
	assert.Equal(t, 440, hp.HP)
}

func TestBuffsFoldStackingDamageMergeNoopAndExpiry(t *testing.T) {
	w := newCombatWorld(t, combat.Config{})
	p1 := spawnPlayer(w, w.Player("a"), "A", 100)
	p2 := spawnPlayer(w, w.Player("b"), "B", 100)
	mob := spawnEnemy(w, "knight", 200, combat.Position{X: 1, Y: 0})

	// Apply two slows (-0.30 for 0.25s = 5 ticks, and -0.50 for 0.1s = 3 ticks) -> strongest negative wins (-0.50).
	cardinaltest.SendSignal(w, combat.ExecuteHookSignal{
		Context: combat.HookContext{
			Caster: p1,
			Target: mob,
			Spec: combat.HookSpec{
				Kind:           combat.HookApplyBuff,
				BuffType:       combat.BuffTypeMovementSpeed,
				ModifierAmount: -0.30,
				DurationSec:    0.25,
			},
		},
	})
	cardinaltest.SendSignal(w, combat.ExecuteHookSignal{
		Context: combat.HookContext{
			Caster: p2,
			Target: mob,
			Spec: combat.HookSpec{
				Kind:           combat.HookApplyBuff,
				BuffType:       combat.BuffTypeMovementSpeed,
				ModifierAmount: -0.50,
				DurationSec:    0.10,
			},
		},
	})
	// Two stacking damage buffs from different casters both add (+0.20 + +0.20 = +0.40).
	cardinaltest.SendSignal(w, combat.ExecuteHookSignal{
		Context: combat.HookContext{
			Caster: p1,
			Target: mob,
			Spec: combat.HookSpec{
				Kind:           combat.HookApplyBuff,
				BuffType:       combat.BuffTypeStackingDamage,
				ModifierAmount: 0.20,
				DurationSec:    1.0,
				Tag:            "slam",
			},
		},
	})
	cardinaltest.SendSignal(w, combat.ExecuteHookSignal{
		Context: combat.HookContext{
			Caster: p2,
			Target: mob,
			Spec: combat.HookSpec{
				Kind:           combat.HookApplyBuff,
				BuffType:       combat.BuffTypeStackingDamage,
				ModifierAmount: 0.20,
				DurationSec:    1.0,
				Tag:            "slam",
			},
		},
	})
	w.Tick() // tick 1

	bl, ok := cardinaltest.Get[combat.BuffList](w, mob)
	require.True(t, ok)
	assert.InDelta(t, -0.50, bl.MovementSpeedModifierSum, 1e-5)
	assert.InDelta(t, 0.40, bl.DamageModifierSum, 1e-5)

	// Shorter re-apply of -0.30 slow is a no-op and emits ZERO StatusEffectApplied events.
	cardinaltest.SendSignal(w, combat.ExecuteHookSignal{
		Context: combat.HookContext{
			Caster: p1,
			Target: mob,
			Spec: combat.HookSpec{
				Kind:           combat.HookApplyBuff,
				BuffType:       combat.BuffTypeMovementSpeed,
				ModifierAmount: -0.30,
				DurationSec:    0.10,
			},
		},
	})
	w.Tick() // tick 2
	assert.Empty(t, cardinaltest.Events[combat.StatusEffectApplied](w))

	// Tick 3: the -0.50 slow is still on. Rampage ends a buff on the first tick where the seconds
	// since it began reach its duration, and the float32 0.10 is a hair over the 0.1 s that two
	// 50 ms ticks make.
	w.Tick()
	blHeld, ok := cardinaltest.Get[combat.BuffList](w, mob)
	require.True(t, ok)
	assert.InDelta(t, -0.50, blHeld.MovementSpeedModifierSum, 1e-5)

	// Tick 4: the -0.50 slow expires, leaving the -0.30 slow active!
	w.Tick()
	blAfter, ok := cardinaltest.Get[combat.BuffList](w, mob)
	require.True(t, ok)
	assert.InDelta(t, -0.30, blAfter.MovementSpeedModifierSum, 1e-5)
}

func TestStunAndRemoveStatusEffectWithOverlappingZoneGuard(t *testing.T) {
	w := newCombatWorld(t, combat.Config{})
	p1 := spawnPlayer(w, w.Player("a"), "A", 100)
	mob := spawnEnemy(w, "orc", 200, combat.Position{X: 0, Y: 0})

	// Apply 2s stun and overlapping slow from two frost zones.
	zone1 := w.Spawn("world", combat.AoEZone{AbilityID: "frost", Members: cardinal.ListOf(mob)})
	_ = w.Spawn("world", combat.AoEZone{AbilityID: "frost", Members: cardinal.ListOf(mob)})

	cardinaltest.SendSignal(w, combat.ExecuteHookSignal{
		Context: combat.HookContext{
			Caster: p1, Target: mob,
			Spec: combat.HookSpec{Kind: combat.HookApplyStun, DurationSec: 2.0, EffectID: "s1"},
		},
	})
	cardinaltest.SendSignal(w, combat.ExecuteHookSignal{
		Context: combat.HookContext{
			Caster: p1,
			Target: mob,
			Spec: combat.HookSpec{
				Kind:           combat.HookApplyBuff,
				BuffType:       combat.BuffTypeMovementSpeed,
				ModifierAmount: -0.4,
				DurationSec:    -1,
				Tag:            "frost_slow",
			},
		},
	})
	w.Tick()

	assert.True(t, func() bool { _, ok := cardinaltest.Get[combat.Stunned](w, mob); return ok }())

	// Exiting zone1 while still inside zone2 must NOT remove the slow.
	cardinaltest.SendSignal(w, combat.ExecuteHookSignal{
		Context: combat.HookContext{
			Caster: p1, Target: mob, AbilityID: "frost", AuraEntity: zone1, Trigger: combat.TriggerOnExit,
			Spec: combat.HookSpec{Kind: combat.HookRemoveStatus, StatusKind: combat.StatusKindSlowed},
		},
	})
	w.Tick()

	bl, ok := cardinaltest.Get[combat.BuffList](w, mob)
	require.True(t, ok)
	assert.InDelta(t, -0.4, bl.MovementSpeedModifierSum, 1e-5)

	// Direct cleanse (not OnExit) removes stun and slow cleanly.
	cardinaltest.SendSignal(w, combat.ExecuteHookSignal{
		Context: combat.HookContext{
			Caster: p1, Target: mob,
			Spec: combat.HookSpec{Kind: combat.HookRemoveStatus, StatusKind: ""},
		},
	})
	w.Tick()

	_, stunned := cardinaltest.Get[combat.Stunned](w, mob)
	_, hasBL := cardinaltest.Get[combat.BuffList](w, mob)

	assert.False(t, stunned)
	assert.False(t, hasBL)
}

func TestCommandsOwnershipValidationAndSavepointRejections(t *testing.T) {
	w := newCombatWorld(t, combat.Config{})
	cardinaltest.SetSingleton(w, combat.DebugFlags{EnableDebugCommands: true})

	alice, bob := w.Player("alice"), w.Player("bob")
	pAlice := spawnPlayer(w, alice, "Hero", 100)
	pBob := spawnPlayer(w, bob, "Villain", 100)
	mob := spawnEnemy(w, "imp", 50, combat.Position{})

	// Bob tries to attack Alice's player -> rejected with target_not_owned.
	rUnauthorized := w.Send(bob, combat.AttackPlayerCommand{TargetNickname: "Hero", Damage: 25})
	// Alice attacks her own player -> succeeds.
	rOwn := w.Send(alice, combat.AttackPlayerCommand{TargetNickname: "Hero", Damage: 25})
	// Bob tries to stun Alice's player -> rejected (no authorized targets).
	rBadStun := w.Send(
		bob,
		combat.InflictStatusEffectCommand{Target: pAlice, StatusKind: "stunned", DurationSeconds: 1.0},
	)
	// Bob stuns a mob -> succeeds.
	rMobStun := w.Send(bob, combat.InflictStatusEffectCommand{Target: mob, StatusKind: "stunned", DurationSeconds: 1.0})
	// Unsupported status kind -> rejected cleanly.
	rUnsupported := w.Send(
		bob,
		combat.InflictStatusEffectCommand{Target: mob, StatusKind: "cursed", DurationSeconds: 1.0},
	)

	w.Tick()

	require.Error(t, rUnauthorized.Err())
	assert.Equal(t, "target_not_owned", rUnauthorized.Err().Error())
	require.NoError(t, rOwn.Err())
	require.Error(t, rBadStun.Err())
	require.NoError(t, rMobStun.Err())
	require.Error(t, rUnsupported.Err())

	hpAlice, _ := cardinaltest.Get[combat.Health](w, pAlice)
	assert.Equal(t, 75, hpAlice.HP)

	hpBob, _ := cardinaltest.Get[combat.Health](w, pBob)
	assert.Equal(t, 100, hpBob.HP)

	_, mobStunned := cardinaltest.Get[combat.Stunned](w, mob)
	assert.True(t, mobStunned)
}

func TestContactDamageCooldownCapAndMeleeContactDedup(t *testing.T) {
	phys := &stubPhysics{}
	w := newCombatWorld(t, combat.Config{Physics: phys})
	alice := w.Player("alice")
	player := spawnPlayer(w, alice, "Alice", 500)

	// Spawn 12 enemies in contact: cap is 10 closest, 10-tick cooldown per pair.
	pairs := make([]combat.ContactPair, 12)
	enemies := make([]cardinal.Entity, 12)

	for i := range 12 {
		e := spawnEnemy(w, "slime", 100, combat.Position{X: float64(i + 1), Y: 0})
		enemies[i] = e
		pairs[i] = combat.ContactPair{
			EntityA: player, EntityB: e,
			CategoryA: combat.CollisionCategoryPlayer, CategoryB: combat.CollisionCategoryEnemy,
		}
	}

	cardinaltest.SetSingleton(w, combat.ActiveContacts{Pairs: cardinal.ListOf(pairs...)})
	w.Tick() // tick 1: 10 closest hit for 10 each = 100 dmg -> 400 HP

	hp, _ := cardinaltest.Get[combat.Health](w, player)
	assert.Equal(t, 400, hp.HP)

	// Tick 2: the same 10 closest enemies are still on 10-tick cooldown, so cap+cooldown yields 0 damage.
	w.Tick()
	hp2, _ := cardinaltest.Get[combat.Health](w, player)
	assert.Equal(t, 400, hp2.HP)

	// Only enemies 10 & 11 remain in contact -> they deal 20 damage (400 -> 380 HP).
	cardinaltest.SetSingleton(w, combat.ActiveContacts{Pairs: cardinal.ListOf(pairs[10:]...)})
	w.Tick()
	hp3, _ := cardinaltest.Get[combat.Health](w, player)
	assert.Equal(t, 380, hp3.HP)

	// Melee sweep hitting enemies[0] and enemies[1] twice in the same swing deduplicates via MeleeHistory.
	// Melee is resolved in a Combat Dungeon only, where a player's damage is doubled: the sword's
	// 30 lands as 60, once.
	cardinaltest.SetSingleton(w, combat.GamePhase{ManualCombat: true})

	phys.hits = []cardinal.Entity{enemies[0], enemies[1]}
	meleeKit := combat.AbilityKit{
		AbilityID:  "sword_slash",
		OnMeleeHit: cardinal.ListOf(combat.HookSpec{Kind: combat.HookApplyDamage, Damage: 30}),
	}
	swing := combat.MeleeContactSignal{
		Owner: player, Sequence: 1, Index: 0, Origin: combat.Position{}, Kit: meleeKit,
		Direction: combat.Vec2{X: 1}, Pattern: combat.MeleePatternArc, Reach: 5, ArcDegrees: 90,
		SourceKind: combat.SourceKindArc,
	}

	cardinaltest.SendSignal(w, swing)
	cardinaltest.SendSignal(w, swing)
	w.Tick()

	e0HP, _ := cardinaltest.Get[combat.Health](w, enemies[0])
	assert.Equal(t, 40, e0HP.HP, "duplicate swing contact must not hit the same enemy twice")
}

// TestContactDamageGroupsContactsByPlayer feeds contacts for two players in mixed order, with
// either side of a pair being the player, and expects each player to take only its own hits.
func TestContactDamageGroupsContactsByPlayer(t *testing.T) {
	w := newCombatWorld(t, combat.Config{Physics: &stubPhysics{}})
	alice := spawnPlayer(w, w.Player("alice"), "Alice", 500)
	bob := spawnPlayer(w, w.Player("bob"), "Bob", 500)

	enemies := make([]cardinal.Entity, 6)
	for i := range enemies {
		enemies[i] = spawnEnemy(w, "slime", 100, combat.Position{X: float64(i + 1), Y: 0})
	}

	const (
		player = combat.CollisionCategoryPlayer
		enemy  = combat.CollisionCategoryEnemy
	)

	cardinaltest.SetSingleton(w, combat.ActiveContacts{Pairs: cardinal.ListOf(
		combat.ContactPair{EntityA: bob, EntityB: enemies[3], CategoryA: player, CategoryB: enemy},
		combat.ContactPair{EntityA: alice, EntityB: enemies[2], CategoryA: player, CategoryB: enemy},
		// The enemy is on the A side.
		combat.ContactPair{EntityA: enemies[0], EntityB: alice, CategoryA: enemy, CategoryB: player},
		combat.ContactPair{EntityA: enemies[4], EntityB: bob, CategoryA: enemy, CategoryB: player},
		combat.ContactPair{EntityA: alice, EntityB: enemies[1], CategoryA: player, CategoryB: enemy},
		// Two enemies touching each other deal no contact damage.
		combat.ContactPair{EntityA: enemies[0], EntityB: enemies[1], CategoryA: enemy, CategoryB: enemy},
		// A pair that calls an enemy a player is ignored: enemies[5] is not in the player table.
		combat.ContactPair{EntityA: enemies[5], EntityB: enemies[3], CategoryA: player, CategoryB: enemy},
	)})
	w.Tick()

	aliceHP, _ := cardinaltest.Get[combat.Health](w, alice)
	bobHP, _ := cardinaltest.Get[combat.Health](w, bob)
	skippedHP, _ := cardinaltest.Get[combat.Health](w, enemies[5])

	assert.Equal(t, 470, aliceHP.HP, "three enemies touch Alice")
	assert.Equal(t, 480, bobHP.HP, "two enemies touch Bob")
	assert.Equal(t, 100, skippedHP.HP)

	// Players are handled in ascending entity order, each one's enemies closest first.
	want := []combat.ContactHit{
		{Player: alice, Enemy: enemies[0], Tick: 1},
		{Player: alice, Enemy: enemies[1], Tick: 1},
		{Player: alice, Enemy: enemies[2], Tick: 1},
		{Player: bob, Enemy: enemies[3], Tick: 1},
		{Player: bob, Enemy: enemies[4], Tick: 1},
	}
	assert.Equal(t, want, slices.Collect(cardinaltest.GetSingleton[combat.ContactCooldowns](w).Hits.Values()))
}

func TestAbilityCooldownBuffScalingAndEnemyCleanupCascades(t *testing.T) {
	w := newCombatWorld(t, combat.Config{})
	alice := w.Player("alice")
	player := spawnPlayer(w, alice, "Alice", 100)
	mob := spawnEnemy(w, "skeleton", 20, combat.Position{X: 2, Y: 0})

	// Give player a +100% cooldown haste buff (2x tick rate).
	cardinaltest.Set(w, player, combat.BuffList{CooldownModifierSum: 1.0})

	abilityEnt := w.SpawnChild(player,
		combat.AbilityInstance{Owner: player, Kit: combat.AbilityKit{AbilityID: "dash_strike"}, NumberOfCasts: 1},
		combat.AbilityRuntime{
			OwnerEntity: player, IsAutoCast: false, Phase: combat.AbilityPhaseIdle,
			CooldownRemaining: 0.10, CooldownStarted: true,
		},
	)

	// Also give mob a stun, a DoT, a buff, and a mob ability, each a child entity of the mob, so
	// that destroying the mob takes them all down.
	mobAbility := w.SpawnChild(mob,
		combat.AbilityInstance{Owner: mob, Kit: combat.AbilityKit{AbilityID: "mob_bite"}},
		combat.AbilityRuntime{OwnerEntity: mob},
	)
	cardinaltest.Set(w, mob, combat.Stunned{UntilTick: 100, EffectID: "stun_mob"})
	dotEnt := w.SpawnChild(mob, combat.DoT{
		Target:        mob,
		Source:        player,
		DamagePerTick: 1,
		DurationTicks: 100,
		TickInterval:  20,
		StatusKind:    combat.StatusKindBurning,
	})
	buffEnt := w.SpawnChild(mob, combat.Buff{
		Target:         mob,
		Source:         player,
		BuffType:       combat.BuffTypeMovementSpeed,
		ModifierAmount: -0.2,
		ExpiresAtTick:  100,
		Tag:            "chill",
	})

	// Lethal blow on mob + 1 tick of 2x-speed cooldown finishes 0.10s (dt 0.05 * 2 = 0.10).
	cardinaltest.SendSignal(w, combat.ApplyDamageSignal{Target: mob, Caster: player, Damage: 50})
	w.Tick()

	// Ability finished cooldown and emitted ActiveAbilityCooldownFinished.
	rt, ok := cardinaltest.Get[combat.AbilityRuntime](w, abilityEnt)
	require.True(t, ok)
	assert.False(t, rt.CooldownStarted)
	assert.Equal(t, combat.AbilityPhaseAwaitingCommand, rt.Phase)
	assert.Len(t, cardinaltest.Events[combat.ActiveAbilityCooldownFinished](w), 1)

	// Mob and all its child entities (DoT, Buff, mobAbility) are destroyed, and status removals emitted.
	assert.False(t, w.Alive(mob))
	assert.False(t, w.Alive(dotEnt))
	assert.False(t, w.Alive(buffEnt))
	assert.False(t, w.Alive(mobAbility))
	assert.Len(t, cardinaltest.Events[combat.StatusEffectRemoved](w), 3) // stun + burn DoT + chill buff
}

// combatSim is what one run of the scripted combat scenario produced.
type combatSim struct {
	playerHPs []int
	mobHPs    []int
	damage    []combat.DamageApplied
	removed   []combat.StatusEffectRemoved
	digests   []uint64
	schedule  []cardinal.ScheduledSystem
}

func runCombatSim(t *testing.T) combatSim {
	t.Helper()

	phys := &stubPhysics{}
	w := newCombatWorld(t, combat.Config{Physics: phys})
	cardinaltest.SetSingleton(w, combat.DebugFlags{EnableDebugCommands: true})

	players := make([]cardinal.Entity, 4)
	for i := range players {
		name := "p" + string(rune('1'+i))
		players[i] = spawnPlayer(w, w.Player(name), name, 200)
	}

	mobs := make([]cardinal.Entity, 40)
	for i := range mobs {
		mobs[i] = spawnEnemy(w, "slime", 100+i*5, combat.Position{X: float64(i % 10), Y: float64(i / 10)})
		if i%4 == 0 {
			cardinaltest.Set(w, mobs[i], combat.Stunned{UntilTick: 3, EffectID: "s"})
		}

		if i%5 == 0 {
			cardinaltest.Set(w, mobs[i], combat.RendMark{UntilTick: 4})
		}

		if i%3 == 0 {
			var st combat.StackState
			st.Apply(combat.StackApplication{Key: "chill", Count: 2, DurationTicks: 3}, 0)
			cardinaltest.Set(w, mobs[i], st)
		}
	}

	phys.hits = mobs[:5]

	var sim combatSim

	for tick := range 6 {
		attack := w.Send(w.Player("p1"), combat.AttackPlayerCommand{TargetNickname: "p1", Damage: 5})
		cardinaltest.SendSignal(w, combat.ApplyDamageSignal{
			Target: mobs[tick%len(mobs)], Caster: players[tick%4], Damage: 35,
			SourceKind: combat.SourceKindProjectile,
			Crit:       combat.CritConfig{Chance: 0.5, Multiplier: 1.5},
		})
		w.Tick()
		require.NoError(t, attack.Err())

		sim.damage = append(sim.damage, cardinaltest.Events[combat.DamageApplied](w)...)
		sim.removed = append(sim.removed, cardinaltest.Events[combat.StatusEffectRemoved](w)...)
		sim.digests = append(sim.digests, w.Digest())
	}

	for _, p := range players {
		hp, _ := cardinaltest.Get[combat.Health](w, p)
		sim.playerHPs = append(sim.playerHPs, hp.HP)
	}

	for _, m := range mobs {
		hp, _ := cardinaltest.Get[combat.Health](w, m)
		sim.mobHPs = append(sim.mobHPs, hp.HP)
	}

	sim.schedule = w.Shard().Schedule()

	return sim
}

// TestRampageCombatIsDeterministic runs the same scripted scenario twice and requires the same
// outcome tick for tick. Each run is itself checked against a second shard by the test world.
func TestRampageCombatIsDeterministic(t *testing.T) {
	first, second := runCombatSim(t), runCombatSim(t)

	assert.Equal(t, first.playerHPs, second.playerHPs)
	assert.Equal(t, first.mobHPs, second.mobHPs)
	assert.Equal(t, first.damage, second.damage)
	assert.Equal(t, first.removed, second.removed)
	assert.Equal(t, first.digests, second.digests)
	assert.NotEmpty(t, first.damage, "the scenario must deal damage")
	assert.Less(t, first.playerHPs[0], 200, "the attack commands must land")

	// The schedule is the manifest order, and its access sets still show which neighbouring
	// systems touch disjoint state.
	require.Len(t, first.schedule, 29)
	assert.Equal(t, "combat.MeleeContactSystem", first.schedule[0].Name)
	assert.Equal(t, "projectile_stub.ProjectileResolvedSink", first.schedule[28].Name)

	sharedWave := false

	for i := 1; i < len(first.schedule); i++ {
		if first.schedule[i].Wave == first.schedule[i-1].Wave {
			sharedWave = true
		}
	}

	assert.True(t, sharedWave, "expected at least two neighbouring systems with disjoint access")
}
