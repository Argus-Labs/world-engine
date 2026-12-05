package combat_test

import (
	"fmt"
	"testing"

	"github.com/argus-labs/world-engine/pkg/next/cardinal"
	"github.com/argus-labs/world-engine/pkg/next/examples/rampage/combat"
)

const (
	benchPlayers = 4
	benchMobs    = 200
	// benchHits is the number of ability hits that land each tick.
	benchHits = 10
)

// BenchmarkRampageCombatTick200Mobs runs a full tick of the ported Rampage combat module
// at Rampage-like scale (derived from swarm_config.json & enemy_movement_bench_test.go):
//   - 4 players (each with wildcards, combat stats, 4 ability instances = 16 abilities)
//   - 200 live mobs + 1 boss
//   - 40 active DoTs, 40 active buffs, 20 stunned/stacked/marked mobs
//   - 10 active enemy-player contacts, 10 ability hit hooks, 4 client commands per tick
//
// Sequential hands the shard inputs that were built before the timer started, so it measures the
// tick alone. BuildInputs also builds the 14 inputs inside the loop, as a host that decodes them
// from the wire would: each body is boxed into an interface, which allocates.
func BenchmarkRampageCombatTick200Mobs(b *testing.B) {
	b.Run("Sequential", func(b *testing.B) {
		world := newBenchWorld(b)

		inputs := make([][]cardinal.Input, benchMobs)
		for tick := range inputs {
			inputs[tick] = world.inputs(nil, tick)
		}

		b.ReportAllocs()
		b.ResetTimer()

		for tick := range b.N {
			if _, err := world.shard.Tick(cardinal.TickInput{Inputs: inputs[tick%len(inputs)]}); err != nil {
				b.Fatal(err)
			}
		}
	})

	b.Run("BuildInputs", func(b *testing.B) {
		world := newBenchWorld(b)

		var buf []cardinal.Input

		b.ReportAllocs()
		b.ResetTimer()

		for tick := range b.N {
			buf = world.inputs(buf[:0], tick)

			if _, err := world.shard.Tick(cardinal.TickInput{Inputs: buf}); err != nil {
				b.Fatal(err)
			}
		}
	})
}

// benchWorld is the populated shard the combat benchmark ticks.
type benchWorld struct {
	shard   *cardinal.Shard
	owners  []cardinal.Identity
	names   []string
	players []cardinal.Entity
	mobs    []cardinal.Entity
	hitSpec combat.HookSpec
	hitKit  combat.AbilityKit
}

// inputs appends one tick's inputs to buf: the ability hits landing this tick, then one client
// command per player.
func (w *benchWorld) inputs(buf []cardinal.Input, tick int) []cardinal.Input {
	for k := range benchHits {
		buf = append(buf, cardinal.Input{
			Sender: cardinal.HostIdentity,
			Body: combat.ExecuteHookSignal{
				Context: combat.HookContext{
					Caster: w.players[k%benchPlayers], Target: w.mobs[(tick+k)%benchMobs],
					AbilityID: w.hitKit.AbilityID, Kit: w.hitKit, HasKit: true, Spec: w.hitSpec,
					EntityType: combat.EntityTypeEnemy, SourceKind: combat.SourceKindProjectile,
				},
			},
		})
	}

	for i, owner := range w.owners {
		buf = append(buf, cardinal.Input{
			Sender: owner,
			Body:   combat.AttackPlayerCommand{TargetNickname: w.names[i], Damage: 1},
		})
	}

	return buf
}

func newBenchWorld(b *testing.B) *benchWorld {
	b.Helper()

	phys := &stubPhysics{}

	shard, err := cardinal.NewShard(
		cardinal.ShardOptions{},
		combat.Module(combat.Config{Physics: phys}),
		combat.ProjectileStub(),
	)
	if err != nil {
		b.Fatal(err)
	}

	w := &benchWorld{
		shard: shard,
		hitSpec: combat.HookSpec{
			Kind:           combat.HookApplyDamage,
			Damage:         25,
			ModifierAmount: 10,
			Tag:            "firebolt",
		},
		hitKit: combat.AbilityKit{
			AbilityID: "firebolt",
			Crit:      combat.CritConfig{Chance: 0.25, Multiplier: 1.5},
		},
	}

	if err := cardinal.SetSingleton(shard, combat.DebugFlags{EnableDebugCommands: true}); err != nil {
		b.Fatal(err)
	}

	w.spawnPlayers(b)
	w.spawnMobs(b)

	// 10 active contacts (2-3 per player).
	contacts := make([]combat.ContactPair, 10)
	for i := range contacts {
		contacts[i] = combat.ContactPair{
			EntityA: w.players[i%benchPlayers], EntityB: w.mobs[i],
			CategoryA: combat.CollisionCategoryPlayer, CategoryB: combat.CollisionCategoryEnemy,
		}
	}

	err = cardinal.SetSingleton(shard, combat.ActiveContacts{Pairs: cardinal.ListOf(contacts...)})
	if err != nil {
		b.Fatal(err)
	}

	return w
}

func (w *benchWorld) spawn(b *testing.B, owner cardinal.Identity, components ...any) cardinal.Entity {
	b.Helper()

	e, err := w.shard.Spawn(owner, components...)
	if err != nil {
		b.Fatal(err)
	}

	return e
}

func (w *benchWorld) spawnPlayers(b *testing.B) {
	b.Helper()

	for i := range benchPlayers {
		name := fmt.Sprintf("player_%d", i)
		owner := cardinal.PlayerIdentity(name)

		p := w.spawn(b, owner,
			combat.PlayerTag{Owner: owner, Nickname: name},
			combat.Health{HP: 1000000, MaxHP: 1000000, BaseMaxHP: 1000000},
			combat.Position{X: float64(i * 4), Y: 0},
			combat.Velocity{},
			combat.Metric{},
			combat.Stats{Power: 120, OffensivePotency: 110, SupportivePotency: 100, DamageDealtMultiplier: 1},
			combat.PlayerWildcards{DamageMultiplier: 1.15, ProjectileDamageMultiplier: 1.1, CritDamageBonus: 0.25},
		)

		w.owners = append(w.owners, owner)
		w.names = append(w.names, name)
		w.players = append(w.players, p)

		// 4 ability instances per player (16 total).
		for slot := range 4 {
			w.spawn(b, owner,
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
			)
		}
	}
}

func (w *benchWorld) spawnMobs(b *testing.B) {
	b.Helper()

	const world cardinal.Identity = "world"

	for i := range benchMobs {
		m := w.spawn(b, world,
			combat.EnemyTag{Type: "fodder", IsElite: i%20 == 0},
			combat.EnemyStats{ContactDamage: 5, PierceValue: 1, BodyRadius: 0.5},
			combat.Health{HP: 1000000, MaxHP: 1000000},
			combat.Position{X: float64(i%20) * 1.5, Y: float64(i/20) * 1.5},
		)
		w.mobs = append(w.mobs, m)

		if i < 20 {
			w.markMob(b, m)
		}

		if i < 40 {
			w.spawn(b, world, combat.DoT{
				Target: m, Source: w.players[i%benchPlayers], DamagePerTick: 4, IsInfinite: true,
				TickInterval: 20, ElapsedTickInterval: uint32(i % 20), StatusKind: combat.StatusKindBurning,
				Tag: "burn",
			})
			w.spawn(b, world, combat.Buff{
				Target: m, Source: w.players[i%benchPlayers], BuffType: combat.BuffTypeMovementSpeed,
				ModifierAmount: -0.25, Infinite: true, Tag: "chill",
			})

			if err := cardinal.Set(w.shard, m, combat.BuffList{MovementSpeedModifierSum: -0.25}); err != nil {
				b.Fatal(err)
			}
		}
	}

	// 1 boss.
	w.spawn(b, world,
		combat.EnemyTag{Type: "lava_wyrm", IsBoss: true},
		combat.BossMetadata{BossID: "lava_wyrm", DefenseMultiplier: 15, Featured: true},
		combat.Health{HP: 5000000, MaxHP: 5000000},
		combat.Position{X: 15, Y: 15},
	)
}

// markMob stuns, marks and stacks one mob, so the status systems have work every tick.
func (w *benchWorld) markMob(b *testing.B, m cardinal.Entity) {
	b.Helper()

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

	for _, err := range []error{
		cardinal.Set(w.shard, m, combat.Stunned{UntilTick: 1 << 30, EffectID: "stun"}),
		cardinal.Set(w.shard, m, combat.RendMark{UntilTick: 1 << 30}),
		cardinal.Set(w.shard, m, st),
	} {
		if err != nil {
			b.Fatal(err)
		}
	}
}
