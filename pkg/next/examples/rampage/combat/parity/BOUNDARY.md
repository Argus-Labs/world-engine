# The combat boundary

The parity oracle compares the combat port (`pkg/next/examples/rampage/combat`) with Rampage's own
combat, tick by tick. This file says what "combat" is on each side, what crosses its edge, and how a
value Rampage recorded becomes a value of the port's type. Rampage paths are relative to
`shards/gameplay` at commit `5a9f8988`. Port paths are relative to `pkg/next/examples/rampage/combat`.

## What is inside

Combat is the 31 systems Rampage registers in `main.go` that the port's 28 systems stand for. The
recorder lists them in a trace's header, in run order. Everything else Rampage runs is outside.

| # | Rampage system | Port system |
|---|---|---|
| 0 | `melee.ContactSystem` (type `System`) | `MeleeContactSystem` |
| 1 | `DelayedEventQueuePreSpawnStaleRefsSystem` | none: the port keeps entity values, which never go stale onto a new entity |
| 2 | `EnemyCollisionSystem` | `EnemyCollisionSystem` |
| 3 | `AttackPlayerSystem` | `AttackPlayerSystem` |
| 4 | `StunExpirySystem` | `StunExpirySystem` |
| 5 | `StackExpirySystem` | `StackExpirySystem` |
| 6 | `BuffManagerSystem` | `BuffManagerSystem` |
| 7 | `InvulnerabilityExpirySystem` | `InvulnerabilityExpirySystem` |
| 8 | `DoTTickSystem` | `DoTTickSystem` |
| 9 | `AbilityCooldownSystem` | `AbilityCooldownSystem` |
| 10 | `InflictStatusEffectCommandSystem` | `InflictStatusEffectCommandSystem` |
| 11 | `DelayedEventQueueSystem` | `DelayedEventQueueSystem` |
| 12 | `HookExecutorSystem` | `HookExecutorSystem` |
| 13 | `RendHookSystem` | `RendHookSystem` |
| 14 | `StackHookSystem` | `StackHookSystem` |
| 15 | `ApplyDamageHookSystem` | `ApplyDamageHookSystem` |
| 16 | `ApplyStunHookSystem` | `ApplyStunHookSystem` |
| 17 | `RemoveStatusEffectHookSystem` | `RemoveStatusEffectHookSystem` |
| 18 | `ApplyStatBoostHookSystem` | `ApplyStatBoostHookSystem` |
| 19 | `ApplyDotHookSystem` | `ApplyDotHookSystem` |
| 20 | `DotAddSystem` | none: the port's `ApplyDotHookSystem` adds the DoT itself |
| 21 | `RemoveDotHookSystem` | `RemoveDotHookSystem` |
| 22 | `MobFuseDetonationSystem` | `MobFuseDetonationSystem` |
| 23 | `DamageProcessingSystem` | `DamageProcessingSystem` |
| 24 | `MobDeathExplosionSystem` | `MobDeathExplosionSystem` |
| 25 | `CombatMetricTrackingSystem` | `MetricTrackingSystem` |
| 26 | `PlayerHealthSystem` | `PlayerHealthSystem` |
| 27 | `HealthUpdateEmitterSystem` | `HealthUpdateEmitterSystem` |
| 28 | `DotRemovalSystem` | `DotRemovalSystem` |
| 29 | `EnemyCleanupSystem` | `EnemyCleanupSystem` |
| 30 | `DelayedEventQueueStaleRefsSystem` | none, as for 1 |

`tables_test.go` holds this table as `rampageSystems`; a trace whose header lists other systems
stops the replay. `TestOracleShardMatchesPort` holds the right-hand column to the port's manifest.

## What a trace holds

One line of JSON for each tick, gzipped. A tick is a list of segments in the order Rampage ran them:

- `{"p": k, ...}` is what combat system `k` did: the state it changed (`st`), the system events it
  emitted (`se`) and the client events it sent (`ev`). These are **outputs**: what the port has to do
  itself.
- `{"g": k, ...}` is what every system outside combat did since the last combat system and before
  system `k` (31 for the tail of the tick): state, system events, and the two combat commands queued
  for the tick (`cmd`). These are **inputs**: what the port is given.

State is recorded for every entity that holds one of the recorder's anchor components, as changes
against the last segment: `new`, `set` with the component's whole value, `del`, `gone`. A float32 is
written as `"~"` and its shortest decimal form, a float64 as a JSON number in its shortest form;
both read back to the same bits. The recorder checks on every tick that the changes it wrote
rebuild the state it read, and fails if a combat system emits a system event it does not list.

## How a replay runs

The oracle builds the port's shard with one system of its own before each of the port's 28 and one
after the last (`shard_test.go`). The system before port system `j` is feeder `j`. Inside the port's
tick, each feeder replays the segments Rampage ran at that point:

- a gap goes into the port: rows are written, entities spawned and destroyed, system events sent as
  the port's signals, health intents pushed;
- a combat system's segment goes into the oracle's model of Rampage only.

After the tick the oracle compares everything: which entities are alive, every row of every table,
the five singletons, the health intent queue, every signal sent in the tick and every client event,
each stream in order. Floats are compared bit for bit. It then either leaves the port as it is, or
makes it adopt Rampage's state (the resynced replay).

A feeder is needed, and injecting inputs before the tick is not enough, because systems outside
combat run between combat systems and send on the same streams: a projectile's hit, raised by the
collision system, has to arrive after the melee contact system and before the hook executor.

Before a feeder overwrites a row because a system outside combat wrote it, it compares the port's
row with what Rampage had there. A difference on a row that is overwritten in the same tick would
otherwise never be seen.

The port's manifest is built by unexported functions, so the oracle repeats its declarations
(`oracleModule`). The copy holds no logic. `TestOracleShardMatchesPort` compares the two schedules
and schemas and fails when they drift.

## State

"In" is a row only systems outside combat write: the port is given it. "In/out" is a row both
write: the port is given what the outside wrote and judged on the rest. No row is written by combat
alone. Whether the port writes a table is read off its systems' handles.

| Port table | Rampage component | | Bridge |
|---|---|---|---|
| `Position` | `transform_2d`, `altitude` | in | `X`, `Y` from `Position`; `Altitude` from `Height`, 0 without the component |
| `Velocity` | `velocity_2d` | in/out | `Linear` |
| `PlayerTag` | `playertag`, `bot_tag` | in | `Owner` is the player identity of `PlayerID`; `IsBot` is whether `bot_tag` is there |
| `DashState` | `dash_state` | in/out | `IsDashing`, `DamageTakenMultiplier` |
| `LevelUpMode` | `level_up_mode` | in | `Protected` is `IsActive && !Unprotected`, as `level_up_mode.go:42` |
| `PetShield` | `visual_pet_state` | in/out | the four fields of `Shield` |
| `PlayerWildcards` | `player_wildcards` | in | by name; `DoTMultiplier`, `ProjectileMultiplier`, `AoEMultiplier` to the port's `...DamageMultiplier` |
| `DownedState` | `downed_state` | in/out | by name; `BleedoutDuration` see below |
| `LastHit` | `last_hit` | in/out | by name; empty is no row |
| `Metric` | `combat_metric` | in/out | the seven fields the port has |
| `EnemyTag` | `enemytag` | in | `Type`, `IsElite`, `IsBoss` |
| `EnemyStats` | `enemy_stats` | in | `ContactDamage`, `PierceValue`; `BodyRadius` from `CollisionRadius` |
| `BossMetadata` | `boss_metadata` | in | `BossID`, `DefenseMultiplier`; `Featured` see below |
| `ConstructTag` | `construct` | in/out | a construct the trace has is alive |
| `RoomBound` | `enemy_room_bound` | in/out | `RoomID`, `Active` |
| `MobAbilityState` | `mob_ability_state` | in/out | the two cast-lock ticks |
| `AoEZone` | `aoe` | in | `AbilityID`; `Members` from `EntitiesInside` |
| `Health` | `health` | in/out | by name |
| `Stats` | `combat_stats` | in | by name |
| `Stunned` | `stunned` | in/out | by name; empty is no row |
| `RendMark` | `rend_mark` | in/out | by name; empty is no row |
| `Invulnerable` | `invulnerable` | in/out | by name; empty is no row |
| `StackState` | `stack_state` | in/out | `Entries` by name; no entries is no row |
| `DoT` | `dot` | in/out | by name; `Kit` from `KillTrigger`, `Crit` from the four critical strike fields |
| `Buff` | `buff` | in/out | by name; `ExpiresAtTick`, `Infinite` and `Source` see below |
| `BuffList` | `buff_list` | in/out | the four sums; all zero is no row |
| `AbilityInstance` | `ability_instance` | in | `Owner`, `NumberOfCasts`, `Kit` (see Hooks) |
| `AbilityRuntime` | `ability_runtime` | in/out | the nine fields the port has; `Phase` see below |
| `MeleeHistory` | `melee_strike_history` | not bridged | see Not covered |

| Port singleton | Rampage | | Bridge |
|---|---|---|---|
| `GamePhase` | `IsGameplayPaused`, `IsTowerMode` on `game_phase_state` | in | recorded as the result of Rampage's own two predicates |
| `DebugFlags` | `debug_flags`, and the process flags `EnableDebugCommands`, `ImmortalPlayers` | in | by name |
| `ActiveContacts` | `active_contacts` | in | each pair's entities and category bits, see below |
| `DelayedQueue` | `DelayedEvents` | in/out | `Hooks` and `Deaths`; times see below |
| `ContactCooldowns` | `ContactDamageCooldowns` | in/out | `Hits` by name |

| Port queue | Rampage | | Bridge |
|---|---|---|---|
| `HealthIntent` | `queue_health_intent` | in/out | `Items`: `PlayerEntityID`, `DeltaHP`. `Drained`, the tick Rampage last emptied it, has no counterpart |

Rampage keeps a few facts combat reads outside any component: whether the game is paused or in
tower mode is a function of the phase, and two debug switches are process variables. The recorder
writes them after every system as the component `~derived` of an entity no world has.

## Messages

| Port signal | Rampage system event | Sent by |
|---|---|---|
| `ExecuteHookSignal` | `execute_hook_system_event` | outside (projectiles, casts, AoEs) and combat |
| `DispatchedHookSignal` | `hook_system_event` | combat |
| `ApplyDamageSignal` | `apply_damage_system_event` | combat in the recorded runs; outside too in Rampage |
| `RemoveDoTSignal` | `remove_dot_system_event` | combat |
| `EnemyDeathSignal` | `enemy_death_system` | combat, and outside (the debug command that clears enemies) |
| `BossDeathSignal` | `boss_death_system` | combat, and outside as above |
| `DamageAppliedSignal` | `damage_applied_system_event` | combat |
| `ProjectileDamageResolvedSignal` | `projectile_damage_resolved_system_event` | combat |
| `HealthUpdateRequestSignal` | `health_update_request_system_event` | combat, and outside (player creation) |
| `MeleeContactSignal` | none recorded | see Not covered |

Three system events of Rampage's combat have no signal in the port. The oracle skips them as
outputs, and stops the replay if a system outside combat ever sends one, since that would be an
input it cannot give:

- `add_dot_system_event`: from `ApplyDotHookSystem` to `DotAddSystem`, which the port folds together.
- `player_downed_system`: from `PlayerHealthSystem` to systems outside combat. The port has the
  client event `PlayerDowned` and no signal for other modules.
- `apply_status_effect_request_system_event`: a request to `InflictStatusEffectCommandSystem` from
  other systems. No recorded run sends one.

| Port command | Rampage command | Bridge |
|---|---|---|
| `AttackPlayerCommand` | `attack_player` | `TargetNickname` from `Target`; sender is the player identity of the sender's ID |
| `InflictStatusEffectCommand` | `inflict_status_effect` | by name; `Target` from the ID in `TargetEntityID`; `SourceEntityID` has no counterpart |

| Port event | Rampage event | Bridge |
|---|---|---|
| `DamageApplied` | `damage_applied` | by name; `Damage` is a float32 holding a whole number |
| `EnemyHealthUpdate` | `enemy_health_update` | by name; `Damage` as above |
| `EnemyDeath` | `enemy_death` | `Pos` from `DeathX`, `DeathZ`, `DeathY`; `KilledBy` has no counterpart |
| `BossHealthUpdate` | `boss_health_update` | by name |
| `HealthUpdate` | `health_update` | by name; `HpPercent` has no counterpart |
| `PlayerDowned` | `player_downed` | by name; `Pos` from `X`, `Z` |
| `StatusEffectApplied` | `status_effect_applied` | by name; `VfxID`, `ParentVfxToTarget` have no counterpart |
| `StatusEffectRemoved` | `status_effect_removed` | by name |
| `SpeedBoostApplied` | `speed_boost_applied` | by name |
| `VFXSpawned` | `vfx_spawned` | `VFXID`, `Tag`, source, target, position; the rest has no counterpart |
| `ActiveAbilityCooldownFinished` | `active_ability_cooldown_finished` | by name |
| `BossDeath`, `ConstructHealthUpdate`, `StacksChanged`, `ShieldStateChanged`, `AbilityCooldownReduced` | not emitted by combat in any recorded run | no bridge: the port emitting one is a divergence, and a trace in which Rampage's combat emits an unbridged event stops the replay |

`Timestamp`, which every Rampage event carries, has no counterpart in the port. Who an event is sent
to is not compared: the port routes by an option on the event's declaration, which no tick reads.

## Hooks

A Rampage hook is a name and a bag of parameters. The port's is a kind and a typed `HookSpec`. The
recorder writes the parameters as the object ability JSON holds, each under its shortest key.

- **Kind.** The nine dispatch names the port handles map to its `HookKind` constants
  (`applyDamage_hook` to `apply_damage`, and so on: `hookKinds` in `bridge_test.go`). Any other hook
  keeps Rampage's dispatch name as its kind, and the port passes it through. A hook in an ability's
  list is named by type; the type becomes the dispatch name as in `MapHookTypeToHookName`
  (`ability_cast.go:926`).
- **Spec.** Each field of `HookSpec` is the parameter of the same meaning (`hookSpec`). A parameter
  the hook does not set is the field's zero value. `Damage` is `damagePerTick` for an apply-DoT hook,
  `Tag` is `dotTagToRemove` for a remove-DoT hook. `TargetSelf` is true when `targetId` names the
  caster and false when it is empty or names the target, as `ResolveTargetEntityID` resolves it
  (`hook_context_resolver.go:328`); a numeric `targetId` must be the context's own target or caster.
- **Parameters with no field in `HookSpec`:** `basePowerOnly`, `sourceAbilityId`, `damageType`, and
  every parameter of a hook the port does not handle. `BlastDamageOnDetonate` has no parameter.
- **Context.** `HookContext` is Rampage's field by field. `SourceKind` is a string in Rampage and
  one of four values in the port: `projectile`, `melee` and `aoe` map; `arc`, `orb`, `laser` and
  `direct` all read as unknown. `HookTags`, `ImpactDirection`, and the fields of `ExtraData` the
  port has no field for are dropped.
- **Kit.** `AbilityKit` is made from an ability instance: `AbilityID`, the critical strike settings,
  and the six hook lists the port has (`OnProjectileHit`, `OnKill`, `OnCrit`, `OnStackThreshold`,
  `OnCast`, and `OnMeleeHit` from Rampage's `OnArcHit`). `Tags`, `Scaling` and the other lists are
  dropped.

## Stubs

Everything `stubs.go` declares, and where the oracle gets it:

| Stub | |
|---|---|
| `ServerTickRateHz`, `DefaultPierceValue`, the `EntityType*` and `Cause*` strings | constants, the same as Rampage's; strings cross as they are |
| `CollisionCategoryPlayer`, `CollisionCategoryEnemy` | input: Rampage's bits `1<<3` and `1<<4` (`system/collision_categories.go:7`) map to the port's `1<<0` and `1<<1`; any other category is shifted clear of both |
| `Vec2` | not used by any table or message |
| `Position`, `Velocity`, `PlayerTag`, `DashState`, `LevelUpMode`, `PetShield`, `PlayerWildcards`, `DownedState`, `LastHit`, `Metric`, `EnemyTag`, `EnemyStats`, `BossMetadata`, `ConstructTag`, `RoomBound`, `MobAbilityState`, `AoEZone` | input rows, see State |
| `GamePhase`, `DebugFlags`, `ActiveContacts` (`ContactPair`) | input singletons, see State |
| `PhysicsQuery` | not an input: the oracle answers both queries with nothing, see Not covered |
| `ProjectileStub`, `ProjectileResolvedSink` | the port's stand-in receiver for `ProjectileDamageResolvedSignal`. The oracle's sink receives every signal instead, and the signal is compared as an output |
| `WildcardStat`, `DamageMultiplierFor`, `EffectivePlayerDamageMultiplier`, `Contains` | logic on stubs, exercised through the systems that call it |

Two fields of the port's signals have no field in Rampage's event, and are expected to be zero:
`ApplyDamageSignal.ManualAttack`, which no system of the port sets, and `BossDeathSignal.Featured`,
which the port copies from `BossMetadata.Featured`.

Two fields of stubs are inputs the recorder does not record, so the port is always given their zero:

- `BossMetadata.Featured`. Rampage asks the swarm director when a boss dies (`IsFeaturedBossDeath`,
  `enemy_loot_drop.go:257`). The one boss death in the recorded runs is sent from outside combat.
- `PlayerWildcards.MeleeDamageMultiplier`. Rampage has no such wildcard; its fourth delivery bucket
  is `ArcMultiplier` (`wildcards.go:163`), which the port has no field for.

## Differences that are forced

Each of these is a place where the two sides cannot hold the same bytes, and what the oracle does
about it.

1. **Entity numbers.** Rampage's entity ID is a uint32, and a freed ID goes to the next entity
   created. The port's is an index and a generation. The oracle keeps a map from each life of a
   Rampage ID to a port entity, and compares every entity field by the Rampage ID the port entity
   stands for. A reference Rampage still holds to a dead entity's ID and the port's reference to
   its own dead entity are therefore equal. An ID outside the boundary (a projectile) gets a port
   entity with no rows to stand for it.
2. **Entity numbers in strings.** Both sides build IDs out of entity numbers: `hp_<tick>_<seq>_<entity>`,
   `burning_<entity>`. In a string of the port, a number between underscores that is the value of a
   port entity the oracle knows is read as that entity's Rampage ID (`readEntities`). Numbers below
   2^32 are never read so: they are ticks and counts.
3. **The critical strike roll.** Both seed it with the tick and the entity IDs of caster, target
   and source DoT (`internal/abilities/systems/critical_strike.go:40`; `critTiers`, `math.go:180`). With other entity numbers
   the port rolls other seeds. When a hit whose chance has a fraction comes out as a critical strike
   on one side only, the oracle does not judge the tick: it records one finding, `forced: critical
   strike roll`, and resyncs. `TestCriticalStrikeRoll` covers what that leaves out: it gives the
   port's roll function Rampage's own IDs for every damage in the traces and requires Rampage's
   outcome.
4. **The clock.** Rampage's test world moves its clock one second a tick; production moves it 50 ms.
   Buffs and delayed events are timed by the clock, and the port counts ticks at 20 a second. The
   recorder sets the clock to 50 ms a tick, so the two agree on how long a second is. Rampage's
   delayed events carry times in milliseconds: `ExecuteAt` becomes the first tick at or after the
   time, `CreatedAt` the tick the time falls in. A buff's `ExpiresAtTick` is the first tick at or
   after `StartTime` plus its duration; `Infinite` is a negative duration.
5. **The first tick.** Rampage's first tick is 0, the port's is 1. Rampage's tick 0 only creates
   its singletons. The oracle gives it to the port as the state its tick 1 starts from, so Rampage's
   tick `h` is the port's tick `h` from then on.
6. **Rows Rampage empties.** Rampage keeps `stunned`, `rend_mark`, `invulnerable`, `stack_state`,
   `buff_list` and `last_hit` on an entity for its whole life and empties them; the port deletes the
   row. An empty component and no row are the same state.
7. **Children.** In the port an ability instance is a child of its owner, and a DoT and a buff of
   their target: the port finds them through the parent and destroys them with it (`combat_test.go:744`
   builds them so). Rampage links them by an ID in a field. The oracle spawns an entity from
   outside combat as a child when its component names a live owner or target.
8. **The kill trigger.** A damage event and a DoT carry Rampage's `KillTriggerSnapshot`: the
   ability's hooks, and nothing at all unless it has an `OnKill` or an `OnCrit` hook
   (`kill_trigger_snapshot.go:56`). The port carries the whole kit, always. Both act on `OnKill` and
   `OnCrit` after damage; those two lists are compared, and `AbilityID`, `Crit`, `OnProjectileHit`,
   `OnMeleeHit`, `OnStackThreshold` and `OnCast` of the kit on `ApplyDamageSignal` and `DoT` are
   not. `ApplyDamageSignal.HasKit` has no Rampage field and is not compared. When the port adopts a
   row, these fields stay as the port had them.
9. **Ability phases.** Rampage has six, the port four. Idle, awaiting a command and targeting map
   one to one. Waiting for the cast interval, cooling down and ready to cast all read as casting,
   which is the one phase the port's cooldown system does nothing with.
10. **`BleedoutDuration`.** The port stores a downed player's bleedout on the row; Rampage works it
    out from the count of downs each time (`BleedoutDurationFor`, `resurrection_config.go:99`). The recorder puts Rampage's table
    for the first eight downs in the header, and the expected row holds the entry for its count.
11. **Float width in events.** Rampage sends a VFX's position as float32; the port sends the float64
    it holds. The port's value is rounded to float32 before the two are compared.
12. **The health intent queue.** Nothing outside a tick can take an item off a queue, so the oracle
    cannot make the port adopt Rampage's. A difference there is reported and stays.

## Not covered

- **Melee.** `MeleeContactSystem` asks physics which bodies a swing overlaps and whether a wall
  blocks the line. Rampage does the same against Box2D. The recorder does not record those answers,
  the oracle's `PhysicsQuery` returns nothing, and no recorded run swings a melee weapon.
  `MeleeContactSignal` and `MeleeHistory` are never fed. Covering melee needs the recorder to log
  each query's result and a `PhysicsQuery` that replays them.
- **Systems that never fired.** In the two recorded runs these combat systems ran every tick and
  did nothing on either side: the melee contact system, the two stale-reference systems,
  `StackExpirySystem`, `RendHookSystem`, `StackHookSystem`, `RemoveStatusEffectHookSystem` (it
  received hooks and had nothing to remove), `MobFuseDetonationSystem`, `MobDeathExplosionSystem`.
  The port doing nothing there is checked; what they do when they act is not.
- **Constructs, pet shields, bosses dying to damage, on-kill and on-crit hooks.** No recorded run
  has one inside combat.
- **Tower mode.** `GamePhase.TowerMode` is false on every tick of both runs. A full run of the tower
  was recorded (2000 ticks) and is not checked in: its first 500 ticks fire no combat system `coop`
  does not.
- **Manual attack damage.** The port multiplies damage by 1.25 when `ManualAttack` is set
  (`systems_damage.go:128`); nothing sets it.
- **Replies.** The port answers a refused command with a rejection; Rampage logs and drops it. The
  reply is not compared. That the refused command changed nothing is.
