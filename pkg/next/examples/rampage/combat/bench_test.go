package combat_test

import (
	"fmt"
	"testing"

	"github.com/argus-labs/world-engine/pkg/next/cardinal"
	"github.com/argus-labs/world-engine/pkg/next/examples/rampage/combat"
)

// BenchmarkRampageCombatTick200Mobs runs a full tick of the ported Rampage combat module
// at Rampage-like scale (derived from swarm_config.json & enemy_movement_bench_test.go):
//   - 4 players (each with wildcards, combat stats, 4 ability instances = 16 abilities)
//   - 200 live mobs + 1 boss
//   - 40 active DoTs, 40 active buffs, 20 stunned/stacked/marked mobs
//   - 10 active enemy-player contacts, 10 ability hit hooks, 4 client commands per tick
func BenchmarkRampageCombatTick200Mobs(b *testing.B) {
	for _, parallel := range []bool{false, true} {
		name := "Sequential"
		if parallel {
			name = "Parallel"
		}

		b.Run(name, func(b *testing.B) {
			runRampageCombatBench(b, parallel)
		})
	}
}

func runRampageCombatBench(b *testing.B, parallel bool) {
	b.Helper()

	phys := &stubPhysics{}
	mod := combat.Module(combat.Config{Physics: phys})

	shard, err := cardinal.NewShard(cardinal.ShardOptions{Parallel: parallel}, mod)
	if err != nil {
		b.Fatal(err)
	}

	if err := cardinal.SetSingleton(shard, combat.DebugFlags{EnableDebugCommands: true}); err != nil {
		b.Fatal(err)
	}

	players := make([]cardinal.Entity, 4)
	for i := range players {
		owner := cardinal.Identity(fmt.Sprintf("player_%d", i))

		p, spawnErr := shard.Spawn(owner,
			combat.PlayerTag{Owner: owner, Nickname: string(owner)},
			combat.Health{HP: 1000000, MaxHP: 1000000, BaseMaxHP: 1000000},
			combat.Position{X: float64(i * 4), Y: 0},
			combat.Velocity{},
			combat.Metric{},
			combat.Stats{Power: 120, OffensivePotency: 110, SupportivePotency: 100, DamageDealtMultiplier: 1},
			combat.PlayerWildcards{DamageMultiplier: 1.15, ProjectileDamageMultiplier: 1.1, CritDamageBonus: 0.25},
		)
		if spawnErr != nil {
			b.Fatal(spawnErr)
		}

		players[i] = p

		// 4 ability instances per player (16 total).
		for slot := range 4 {
			if _, abErr := shard.Spawn(owner,
				combat.AbilityInstance{
					Owner:         p,
					Kit:           combat.AbilityKit{AbilityID: fmt.Sprintf("ab_%d", slot)},
					NumberOfCasts: 1,
				},
				combat.AbilityRuntime{
					OwnerEntity:       p,
					IsAutoCast:        slot < 3,
					Phase:             combat.AbilityPhaseIdle,
					CooldownRemaining: 1000,
					CooldownStarted:   true,
				},
			); abErr != nil {
				b.Fatal(abErr)
			}
		}
	}

	mobs := make([]cardinal.Entity, 200)
	for i := range mobs {
		m, spawnErr := shard.Spawn("world",
			combat.EnemyTag{Type: "fodder", IsElite: i%20 == 0},
			combat.EnemyStats{ContactDamage: 5, PierceValue: 1, BodyRadius: 0.5},
			combat.Health{HP: 1000000, MaxHP: 1000000},
			combat.Position{X: float64(i%20) * 1.5, Y: float64(i/20) * 1.5},
		)
		if spawnErr != nil {
			b.Fatal(spawnErr)
		}

		mobs[i] = m

		if i < 20 {
			_ = cardinal.Set(shard, m, combat.Stunned{UntilTick: 1 << 30, EffectID: "stun"})
			_ = cardinal.Set(shard, m, combat.RendMark{UntilTick: 1 << 30})

			var st combat.StackState
			st.Apply(
				combat.StackApplication{
					Key:           "sliced",
					Count:         3,
					DurationTicks: 1 << 30,
					SlowPerStep:   0.15,
					SlowStepSize:  3,
				},
				0,
			)
			_ = cardinal.Set(shard, m, st)
		}

		if i < 40 {
			if _, dErr := shard.Spawn("world", combat.DoT{
				Target: m, Source: players[i%4], DamagePerTick: 4, IsInfinite: true,
				TickInterval: 20, ElapsedTickInterval: uint32(i % 20), StatusKind: combat.StatusKindBurning,
				Tag: "burn",
			}); dErr != nil {
				b.Fatal(dErr)
			}

			if _, bErr := shard.Spawn("world", combat.Buff{
				Target: m, Source: players[i%4], BuffType: combat.BuffTypeMovementSpeed,
				ModifierAmount: -0.25, Infinite: true, Tag: "chill",
			}); bErr != nil {
				b.Fatal(bErr)
			}

			_ = cardinal.Set(shard, m, combat.BuffList{MovementSpeedModifierSum: -0.25})
		}
	}

	// 1 boss.
	if _, bossErr := shard.Spawn("world",
		combat.EnemyTag{Type: "lava_wyrm", IsBoss: true},
		combat.BossMetadata{BossID: "lava_wyrm", DefenseMultiplier: 15, Featured: true},
		combat.Health{HP: 5000000, MaxHP: 5000000},
		combat.Position{X: 15, Y: 15},
	); bossErr != nil {
		b.Fatal(bossErr)
	}

	// 10 active contacts (2-3 per player).
	contacts := make([]combat.ContactPair, 10)
	for i := range contacts {
		contacts[i] = combat.ContactPair{
			EntityA: players[i%4], EntityB: mobs[i],
			CategoryA: combat.CollisionCategoryPlayer, CategoryB: combat.CollisionCategoryEnemy,
		}
	}

	if err := cardinal.SetSingleton(shard, combat.ActiveContacts{Pairs: contacts}); err != nil {
		b.Fatal(err)
	}

	hitSpec := combat.HookSpec{
		Kind:           combat.HookApplyDamage,
		Damage:         25,
		ModifierAmount: 10,
		Tag:            "firebolt",
	}
	hitKit := combat.AbilityKit{
		AbilityID: "firebolt",
		Crit:      combat.CritConfig{Chance: 0.25, Multiplier: 1.5},
	}

	b.ReportAllocs()
	b.ResetTimer()

	for tick := range b.N {
		// 10 ability hits landing this tick.
		for k := range 10 {
			if err := cardinal.SendSignal(shard, combat.ExecuteHookSignal{
				Context: combat.HookContext{
					Caster: players[k%4], Target: mobs[(tick+k)%200],
					AbilityID: hitKit.AbilityID, Kit: hitKit, HasKit: true, Spec: hitSpec,
					EntityType: combat.EntityTypeEnemy, SourceKind: combat.SourceKindProjectile,
				},
			}); err != nil {
				b.Fatal(err)
			}
		}

		// 4 client commands per tick.
		for pIdx := range 4 {
			owner := cardinal.Identity(fmt.Sprintf("player_%d", pIdx))
			if _, err := cardinal.EnqueueTyped(shard, owner, combat.AttackPlayerCommand{
				TargetNickname: string(owner), Damage: 1,
			}); err != nil {
				b.Fatal(err)
			}
		}

		if _, err := shard.Tick(); err != nil {
			b.Fatal(err)
		}
	}
}
