package combat

import "github.com/argus-labs/world-engine/pkg/world"

// Config provides immutable game data and external stubs injected into combat systems at startup.
type Config struct {
	Physics           PhysicsQuery
	BlastMobTypes     map[string]string
	BlastAbilities    map[string]AbilityKit
	BleedoutDurations []float64
}

// Module declares Rampage's combat module manifest: every table, singleton, signal, command,
// event, and system in exact Rampage tick execution order.
func Module(cfg Config) world.ModuleDef {
	blastMobs := cfg.BlastMobTypes
	if blastMobs == nil {
		blastMobs = map[string]string{"exploding_mob": "exploding_mob_blast"}
	}

	parts := make([]world.Part, 0, 96)
	parts = append(parts, stateParts()...)
	parts = append(parts, messageParts()...)
	parts = append(parts, systemParts(cfg, blastMobs)...)

	return world.Module("combat", parts...)
}

func stateParts() []world.Part {
	return []world.Part{
		// Stubbed cross-feature state components.
		world.Component[Position](world.Public),
		world.Component[Velocity](world.Public),
		world.Component[PlayerTag](world.Public),
		world.Component[DashState](world.Public),
		world.Component[LevelUpMode](world.Owner),
		world.Component[PetShield](world.Public),
		world.Component[PlayerWildcards](world.Owner),
		world.Component[DownedState](world.Public),
		world.Component[LastHit](world.Private),
		world.Component[Metric](world.Public),
		world.Component[EnemyTag](world.Public),
		world.Component[EnemyStats](world.Private),
		world.Component[BossMetadata](world.Public),
		world.Component[ConstructTag](world.Public),
		world.Component[RoomBound](world.Private),
		world.Component[MobAbilityState](world.Private),
		world.Component[AoEZone](world.Private),

		// Core combat components.
		world.Component[Health](world.Public),
		world.Component[Stats](world.Private),
		world.Component[Stunned](world.Public),
		world.Component[RendMark](world.Public),
		world.Component[Invulnerable](world.Public),
		world.Component[StackState](world.Public),
		world.Component[DoT](world.Private),
		world.Component[Buff](world.Private),
		world.Component[BuffList](world.Public),
		world.Component[AbilityInstance](world.Private),
		world.Component[AbilityRuntime](world.Owner),
		world.Component[MeleeHistory](world.Private),

		// Singletons (persistent across ticks and pauses).
		world.Singleton[GamePhase](world.Public),
		world.Singleton[DebugFlags](world.Private),
		world.Singleton[ActiveContacts](world.Private),
		world.Singleton[DelayedQueue](world.Private),
		world.Singleton[ContactCooldowns](world.Private),

		// Queues (persistent until drained).
		world.Queue[HealthIntent](),
	}
}

func messageParts() []world.Part {
	return []world.Part{
		// Intra-tick signals (ephemeral, auto-cleared every tick).
		//
		// The three External ones are also fed from outside combat: projectiles and abilities
		// raise hooks, hazards and other modules deal damage, and melee input reports contacts.
		// External lets the host, or a test, stand in for those senders.
		world.Signal[ExecuteHookSignal](world.External),
		world.Signal[DispatchedHookSignal](),
		world.Signal[ApplyDamageSignal](world.External),
		world.Signal[RemoveDoTSignal](),
		world.Signal[EnemyDeathSignal](),
		world.Signal[BossDeathSignal](),
		world.Signal[DamageAppliedSignal](),
		world.Signal[ProjectileDamageResolvedSignal](),
		world.Signal[HealthUpdateRequestSignal](),
		world.Signal[MeleeContactSignal](world.External),

		// Inbound client commands.
		world.Command[AttackPlayerCommand](),
		world.Command[InflictStatusEffectCommand](),

		// Outbound client events.
		world.Event[DamageApplied](world.About(func(e DamageApplied) world.Entity { return e.Target })),
		world.Event[EnemyHealthUpdate](world.About(func(e EnemyHealthUpdate) world.Entity { return e.Enemy })),
		world.Event[EnemyDeath](world.About(func(e EnemyDeath) world.Entity { return e.Enemy })),
		world.Event[BossHealthUpdate](world.About(func(e BossHealthUpdate) world.Entity { return e.Boss })),
		world.Event[BossDeath](world.About(func(e BossDeath) world.Entity { return e.Boss })),
		world.Event[ConstructHealthUpdate](
			world.About(func(e ConstructHealthUpdate) world.Entity { return e.Construct }),
		),
		world.Event[HealthUpdate](world.About(func(e HealthUpdate) world.Entity { return e.Entity })),
		world.Event[PlayerDowned](world.About(func(e PlayerDowned) world.Entity { return e.Player })),
		world.Event[StatusEffectApplied](
			world.About(func(e StatusEffectApplied) world.Entity { return e.Target }),
		),
		world.Event[StatusEffectRemoved](
			world.About(func(e StatusEffectRemoved) world.Entity { return e.Target }),
		),
		world.Event[SpeedBoostApplied](
			world.About(func(e SpeedBoostApplied) world.Entity { return e.Target }),
		),
		world.Event[StacksChanged](world.About(func(e StacksChanged) world.Entity { return e.Target })),
		world.Event[ShieldStateChanged](
			world.About(func(e ShieldStateChanged) world.Entity { return e.Owner }),
		),
		world.Event[ActiveAbilityCooldownFinished](
			world.About(func(e ActiveAbilityCooldownFinished) world.Entity { return e.Owner }),
		),
		world.Event[AbilityCooldownReduced](
			world.About(func(e AbilityCooldownReduced) world.Entity { return e.Owner }),
		),
		world.Event[VFXSpawned](world.About(func(e VFXSpawned) world.Entity { return e.Target })),
	}
}

func systemParts(cfg Config, blastMobs map[string]string) []world.Part {
	return []world.Part{
		// 1. Melee & contact inputs.
		world.System(MeleeContactSystem{Physics: cfg.Physics}),
		world.System[EnemyCollisionSystem](),

		// 2. Combat commands, status expiry, and DoT ticks.
		world.System[AttackPlayerSystem](),
		world.System[StunExpirySystem](),
		world.System[StackExpirySystem](),
		world.System[BuffManagerSystem](),
		world.System[InvulnerabilityExpirySystem](),
		world.System[DoTTickSystem](),

		// 3. Ability cooldowns, status command, delayed queue, and hook executor.
		world.System[AbilityCooldownSystem](),
		world.System[InflictStatusEffectCommandSystem](),
		world.System[DelayedEventQueueSystem](),
		world.System[HookExecutorSystem](),

		// 4. Hook handlers (impact & effect).
		world.System[RendHookSystem](),
		world.System[StackHookSystem](),
		world.System[ApplyDamageHookSystem](),
		world.System[ApplyStunHookSystem](),
		world.System[RemoveStatusEffectHookSystem](),
		world.System[ApplyStatBoostHookSystem](),
		world.System[ApplyDotHookSystem](),
		world.System[RemoveDotHookSystem](),

		// 5. Fuse expiry, central damage resolution, and death reactions.
		world.System(MobFuseDetonationSystem{BlastMobTypes: blastMobs}),
		world.System(DamageProcessingSystem{BlastMobTypes: blastMobs}),
		world.System(MobDeathExplosionSystem{
			BlastMobTypes:  blastMobs,
			BlastAbilities: cfg.BlastAbilities,
		}),
		world.System[MetricTrackingSystem](),

		// 6. Player health resolution and health update dedup emitter.
		world.System(PlayerHealthSystem{BleedoutDurations: cfg.BleedoutDurations}),
		world.System[HealthUpdateEmitterSystem](),

		// 7. Teardown & cleanup.
		world.System[DotRemovalSystem](),
		world.System[EnemyCleanupSystem](),
	}
}
