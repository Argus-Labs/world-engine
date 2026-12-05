package combat

import "github.com/argus-labs/world-engine/pkg/next/cardinal"

// Config provides immutable game data and external stubs injected into combat systems at startup.
type Config struct {
	Physics           PhysicsQuery
	BlastMobTypes     map[string]string
	BlastAbilities    map[string]AbilityKit
	BleedoutDurations []float64
}

// Module declares Rampage's combat module manifest: every table, singleton, signal, command,
// event, and system in exact Rampage tick execution order.
func Module(cfg Config) cardinal.ModuleDef {
	blastMobs := cfg.BlastMobTypes
	if blastMobs == nil {
		blastMobs = map[string]string{"exploding_mob": "exploding_mob_blast"}
	}

	parts := make([]cardinal.Part, 0, 96)
	parts = append(parts, stateParts()...)
	parts = append(parts, messageParts()...)
	parts = append(parts, systemParts(cfg, blastMobs)...)

	return cardinal.Module("combat", parts...)
}

func stateParts() []cardinal.Part {
	return []cardinal.Part{
		// Stubbed cross-feature state components.
		cardinal.Component[Position](cardinal.Public),
		cardinal.Component[Velocity](cardinal.Public),
		cardinal.Component[PlayerTag](cardinal.Public),
		cardinal.Component[DashState](cardinal.Public),
		cardinal.Component[LevelUpMode](cardinal.Owner),
		cardinal.Component[PetShield](cardinal.Public),
		cardinal.Component[PlayerWildcards](cardinal.Owner),
		cardinal.Component[DownedState](cardinal.Public),
		cardinal.Component[LastHit](cardinal.Private),
		cardinal.Component[Metric](cardinal.Public),
		cardinal.Component[EnemyTag](cardinal.Public),
		cardinal.Component[EnemyStats](cardinal.Private),
		cardinal.Component[BossMetadata](cardinal.Public),
		cardinal.Component[ConstructTag](cardinal.Public),
		cardinal.Component[RoomBound](cardinal.Private),
		cardinal.Component[MobAbilityState](cardinal.Private),
		cardinal.Component[AoEZone](cardinal.Private),

		// Core combat components.
		cardinal.Component[Health](cardinal.Public),
		cardinal.Component[Stats](cardinal.Private),
		cardinal.Component[Stunned](cardinal.Public),
		cardinal.Component[RendMark](cardinal.Public),
		cardinal.Component[Invulnerable](cardinal.Public),
		cardinal.Component[StackState](cardinal.Public),
		cardinal.Component[DoT](cardinal.Private),
		cardinal.Component[Buff](cardinal.Private),
		cardinal.Component[BuffList](cardinal.Public),
		cardinal.Component[AbilityInstance](cardinal.Private),
		cardinal.Component[AbilityRuntime](cardinal.Owner),
		cardinal.Component[MeleeHistory](cardinal.Private),

		// Singletons (persistent across ticks and pauses).
		cardinal.Singleton[GamePhase](cardinal.Public),
		cardinal.Singleton[DebugFlags](cardinal.Private),
		cardinal.Singleton[ActiveContacts](cardinal.Private),
		cardinal.Singleton[DelayedQueue](cardinal.Private),
		cardinal.Singleton[ContactCooldowns](cardinal.Private),

		// Queues (persistent until drained).
		cardinal.Queue[HealthIntent](),
	}
}

func messageParts() []cardinal.Part {
	return []cardinal.Part{
		// Intra-tick signals (ephemeral, auto-cleared every tick).
		//
		// The three External ones are also fed from outside combat: projectiles and abilities
		// raise hooks, hazards and other modules deal damage, and melee input reports contacts.
		// External lets the host, or a test, stand in for those senders.
		cardinal.Signal[ExecuteHookSignal](cardinal.External),
		cardinal.Signal[DispatchedHookSignal](),
		cardinal.Signal[ApplyDamageSignal](cardinal.External),
		cardinal.Signal[RemoveDoTSignal](),
		cardinal.Signal[EnemyDeathSignal](),
		cardinal.Signal[BossDeathSignal](),
		cardinal.Signal[DamageAppliedSignal](),
		cardinal.Signal[ProjectileDamageResolvedSignal](),
		cardinal.Signal[HealthUpdateRequestSignal](),
		cardinal.Signal[MeleeContactSignal](cardinal.External),

		// Inbound client commands.
		cardinal.Command[AttackPlayerCommand](),
		cardinal.Command[InflictStatusEffectCommand](),

		// Outbound client events.
		cardinal.Event[DamageApplied](cardinal.About(func(e DamageApplied) cardinal.Entity { return e.Target })),
		cardinal.Event[EnemyHealthUpdate](cardinal.About(func(e EnemyHealthUpdate) cardinal.Entity { return e.Enemy })),
		cardinal.Event[EnemyDeath](cardinal.About(func(e EnemyDeath) cardinal.Entity { return e.Enemy })),
		cardinal.Event[BossHealthUpdate](cardinal.About(func(e BossHealthUpdate) cardinal.Entity { return e.Boss })),
		cardinal.Event[BossDeath](cardinal.About(func(e BossDeath) cardinal.Entity { return e.Boss })),
		cardinal.Event[ConstructHealthUpdate](
			cardinal.About(func(e ConstructHealthUpdate) cardinal.Entity { return e.Construct }),
		),
		cardinal.Event[HealthUpdate](cardinal.About(func(e HealthUpdate) cardinal.Entity { return e.Entity })),
		cardinal.Event[PlayerDowned](cardinal.About(func(e PlayerDowned) cardinal.Entity { return e.Player })),
		cardinal.Event[StatusEffectApplied](
			cardinal.About(func(e StatusEffectApplied) cardinal.Entity { return e.Target }),
		),
		cardinal.Event[StatusEffectRemoved](
			cardinal.About(func(e StatusEffectRemoved) cardinal.Entity { return e.Target }),
		),
		cardinal.Event[SpeedBoostApplied](
			cardinal.About(func(e SpeedBoostApplied) cardinal.Entity { return e.Target }),
		),
		cardinal.Event[StacksChanged](cardinal.About(func(e StacksChanged) cardinal.Entity { return e.Target })),
		cardinal.Event[ShieldStateChanged](
			cardinal.About(func(e ShieldStateChanged) cardinal.Entity { return e.Owner }),
		),
		cardinal.Event[ActiveAbilityCooldownFinished](
			cardinal.About(func(e ActiveAbilityCooldownFinished) cardinal.Entity { return e.Owner }),
		),
		cardinal.Event[AbilityCooldownReduced](
			cardinal.About(func(e AbilityCooldownReduced) cardinal.Entity { return e.Owner }),
		),
		cardinal.Event[VFXSpawned](cardinal.About(func(e VFXSpawned) cardinal.Entity { return e.Target })),
	}
}

func systemParts(cfg Config, blastMobs map[string]string) []cardinal.Part {
	return []cardinal.Part{
		// 1. Melee & contact inputs.
		cardinal.System(MeleeContactSystem{Physics: cfg.Physics}),
		cardinal.System[EnemyCollisionSystem](),

		// 2. Combat commands, status expiry, and DoT ticks.
		cardinal.System[AttackPlayerSystem](),
		cardinal.System[StunExpirySystem](),
		cardinal.System[StackExpirySystem](),
		cardinal.System[BuffManagerSystem](),
		cardinal.System[InvulnerabilityExpirySystem](),
		cardinal.System[DoTTickSystem](),

		// 3. Ability cooldowns, status command, delayed queue, and hook executor.
		cardinal.System[AbilityCooldownSystem](),
		cardinal.System[InflictStatusEffectCommandSystem](),
		cardinal.System[DelayedEventQueueSystem](),
		cardinal.System[HookExecutorSystem](),

		// 4. Hook handlers (impact & effect).
		cardinal.System[RendHookSystem](),
		cardinal.System[StackHookSystem](),
		cardinal.System[ApplyDamageHookSystem](),
		cardinal.System[ApplyStunHookSystem](),
		cardinal.System[RemoveStatusEffectHookSystem](),
		cardinal.System[ApplyStatBoostHookSystem](),
		cardinal.System[ApplyDotHookSystem](),
		cardinal.System[RemoveDotHookSystem](),

		// 5. Fuse expiry, central damage resolution, and death reactions.
		cardinal.System(MobFuseDetonationSystem{BlastMobTypes: blastMobs}),
		cardinal.System(DamageProcessingSystem{BlastMobTypes: blastMobs}),
		cardinal.System(MobDeathExplosionSystem{
			BlastMobTypes:  blastMobs,
			BlastAbilities: cfg.BlastAbilities,
		}),
		cardinal.System[MetricTrackingSystem](),

		// 6. Player health resolution and health update dedup emitter.
		cardinal.System(PlayerHealthSystem{BleedoutDurations: cfg.BleedoutDurations}),
		cardinal.System[HealthUpdateEmitterSystem](),

		// 7. Teardown & cleanup.
		cardinal.System[DotRemovalSystem](),
		cardinal.System[EnemyCleanupSystem](),
	}
}
