# The combat boundary

The parity oracle compares the combat port (`pkg/next/examples/rampage/combat`) with Rampage's own
combat, tick by tick. This file says what "combat" is on each side, what crosses its edge, and how a
value Rampage recorded becomes a value of the port's type. Rampage paths are relative to
`shards/gameplay` at commit `5a9f8988`. Port paths are relative to `pkg/next/examples/rampage/combat`,
and the port is the one of `3fa7d550`, after the fixes DIVERGENCES.md lists under Still open.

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
  itself. It also holds the physics queries the system made (`q`), in the order it made them, each
  with its request and physics's answer. Those are **inputs**: see Physics.
- `{"g": k, ...}` is what every system outside combat did since the last combat system and before
  system `k` (31 for the tail of the tick): state, system events, and the two combat commands queued
  for the tick (`cmd`). These are **inputs**: what the port is given.

State is recorded for every entity that holds one of the recorder's anchor components, as changes
against the last segment: `new`, `set` with the component's whole value, `del`, `gone`. A float32 is
written as `"~"` and its shortest decimal form, a float64 as a JSON number in its shortest form;
both read back to the same bits. The recorder checks on every tick that the changes it wrote
rebuild the state it read, and fails if a combat system emits a system event it does not list, or
if physics reported no query in the whole run, which is what a build against the stock physics
plugin gives (`testdata/recorder/README.md`). The format is `rampage-combat-trace/3`; a trace of
another format stops the replay.

## How a replay runs

The oracle builds the port's shard with one system of its own before each of the port's 28 and one
after the last (`shard_test.go`). The system before port system `j` is feeder `j`. Inside the port's
tick, each feeder replays the segments Rampage ran at that point:

- a gap goes into the port: rows are written, entities spawned and destroyed, system events sent as
  the port's signals, health intents pushed;
- a combat system's segment goes into the oracle's model of Rampage only.

After the tick the oracle compares everything: which entities are alive, every row of every table,
the five singletons, the health intent queue, every signal sent in the tick and every client event,
each stream in order, and the physics queries the port made against the ones Rampage made. Floats
are compared bit for bit. It then either leaves the port as it is, or makes it adopt Rampage's
state (the resynced replay).

`TestParity` replays four runs: `coop`, `combat-commands`, `dungeon` and `arsenal`
(`testdata/recorder/README.md` says what each is). `PARITY_RUN=<run>` replays one.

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
| `PlayerTag` | `playertag`, `bot_tag`, `level` | in | `Owner` is the player identity of `PlayerID`; `IsBot` is whether `bot_tag` is there; `Level` is the `Level` of the component `level`, which Rampage keeps apart |
| `DashState` | `dash_state` | in/out | `IsDashing`, `DamageTakenMultiplier` |
| `LevelUpMode` | `level_up_mode` | in | `Protected` is `IsActive && !Unprotected`, as `level_up_mode.go:42` |
| `PetShield` | `visual_pet_state` | in/out | the four fields of `Shield` |
| `PlayerWildcards` | `player_wildcards` | in | by name, `FocusMultiplier` among them; `DoTMultiplier`, `ProjectileMultiplier`, `ArcMultiplier`, `AoEMultiplier` to the port's `...DamageMultiplier`. No recorded player holds a wildcard: every multiplier is 0 in all four runs |
| `DownedState` | `downed_state` | in/out | by name; `BleedoutDuration` see below |
| `LastHit` | `last_hit` | in/out | by name; empty is no row |
| `Metric` | `combat_metric` | in/out | the seven fields the port has |
| `EnemyTag` | `enemytag` | in | `Type`, `IsElite`, `IsBoss` |
| `EnemyStats` | `enemy_stats`, `~body` | in | `ContactDamage`, `PierceValue`; `BodyRadius` from the derived `~body`, see below |
| `BossMetadata` | `boss_metadata`, `~boss` | in | `BossID`, `DefenseMultiplier`; `Featured` from the derived `~boss`, see below |
| `ConstructTag` | `construct` | in/out | `IsAlive`, which Rampage's damage system clears on the killing hit (`damage_processing.go:548`) |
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
| `MeleeHistory` | `melee_strike_history` | in/out | `Sequence`, `Index`, `Targets`, `HasTip`, and `Tip` from `TipX` and `TipZ`: where a thrust's tip stood when the swing's last contact ended. Rampage keeps a swing's history on an entity of its own that names the player as `Owner`; the port's row is on the player. `TargetSerials`, `OwnerSerial` and `Floor` have no counterpart: the serials tell an entity from a later holder of its ID, which a port entity never is, and the port has no floor (see Not covered) |

| Port singleton | Rampage | | Bridge |
|---|---|---|---|
| `GamePhase` | `IsGameplayPaused`, `IsTowerMode` and `combatmovequery.Enabled` on `game_phase_state` | in | `Paused`, `TowerMode`, `ManualCombat`: recorded as the result of Rampage's own three predicates |
| `DebugFlags` | `debug_flags`, and the process flags `EnableDebugCommands`, `ImmortalPlayers` | in | by name |
| `ActiveContacts` | `active_contacts` | in | each pair's entities and category bits, see below |
| `DelayedQueue` | `DelayedEvents` | in/out | `Hooks` and `Deaths`; times see below |
| `ContactCooldowns` | `ContactDamageCooldowns` | in/out | `Hits` by name |

| Port queue | Rampage | | Bridge |
|---|---|---|---|
| `HealthIntent` | `queue_health_intent` | in/out | `Items`: `PlayerEntityID`, `DeltaHP`. `Drained`, the tick Rampage last emptied it, has no counterpart |

Rampage keeps a few facts combat reads outside any component, and the recorder writes each as a
component whose name starts with `~`, which no component of Rampage's does:

- `~derived`, on an entity no world has, after every system: whether the game is paused or in tower
  mode, which are functions of the phase; two debug switches that are process variables; and
  `ManualCombat`, whether the match is a Combat Dungeon (`combatmovequery.Enabled`,
  `internal/combatmove/query/query.go:17`), where players attack by hand. It is
  `GamePhase.ManualCombat`, which the port's melee system reads to resolve contacts at all and its
  damage system to double what a player deals (`systems_melee.go:39`, `systems_damage.go:161`).
- `~boss`, on every boss: `Featured`, the answer of the swarm director to `IsFeaturedBossDeath`,
  which Rampage asks when the boss dies (`internal/player/systems/combat_metric_tracking.go:126`).
  It is false for the one boss of the four runs.
- `~body`, on every enemy with a physics body: `Radius`, the radius of the body's first shape, or 0
  for a body without one. It is the size of the target in the melee system's test of whether a
  move's shape touches it (`EnemyBodyRadius`, `system/collision_radius.go:40`;
  `internal/melee/internal/systems/system.go:140`); `enemy_stats.CollisionRadius` is another
  number, 0 for most mobs. Both sides take 0.5 for a body with no radius.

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
| `MeleeContactSignal` | none: the items of the queue `melee_contact_interval` | outside (the combat-move systems); an input only |

Rampage hands its melee system a swing through a queue, one item for each interval of the swing
(`Contact`, `internal/combatmove/events/intent.go:22`), and the melee system empties it. Before the
port's melee system runs, the oracle sends one `MeleeContactSignal` for each item
(`sigMeleeContact`, `melee_test.go`):

- `Owner`, `Sequence`, `Index`, `From` and `To` by name; `Origin` from `X` and `Z`; `Direction` from
  `DirectionX` and `DirectionZ`;
- `Pattern`, `Reach`, `ArcDegrees` and `Radius` from the move's `Shape`, and `SourceKind` from the
  move's delivery kind, as a hook context's is read (see Hooks);
- `Kit` from the player's ability instance of the move's `AbilityID`, and an empty kit when the
  player has none, for which neither side resolves a contact.

That is everything Rampage's melee system reads of an item to find a swing's hits. What the signal
does not carry:

- `Floor` and `OwnerSerial`, which guard a reference the port holds as an entity;
- `Actor`, the combat-move entity: a mana credit is paid to it, and a history an older save kept on
  it is moved to an entity of its own (`internal/melee/internal/systems/system.go:96`);
- `LegacyHits`, the hits a swing of sequence 0 starts from (`system.go:113` there). None of the 96
  recorded items has any, or a sequence of 0;
- the rest of the move, its ID, timings, markers, motion and rules, which the melee system does not
  read.

A `Sequence` or `Index` that does not fit the signal's uint32 stops the replay, and so does a
delivery kind Rampage does not have.

No signal says that a damage is dealt by hand. Rampage asks, for every damage it resolves, whether
the caster is a player of a Combat Dungeon, and doubles what such a player deals to an enemy, a
boss or a construct (`damage_processing.go:50`); the port asks the same of `GamePhase.ManualCombat`
and the caster's `PlayerTag` (`dealtByManualPlayer`, `systems_damage.go:311`). The doubled amount is
compared where both sides report it, on `DamageAppliedSignal` and the events after it.

`BossDeathSignal.Featured`, which the port copies from `BossMetadata.Featured`, is expected to be
false: Rampage's event does not carry it, and no recorded boss is featured. A run with a featured
boss would need the oracle to keep the answer past the boss's death, which it does not do.

Four system events of Rampage's combat have no signal in the port. The oracle skips them as
outputs, and stops the replay if a system outside combat ever sends one, since that would be an
input it cannot give:

- `melee_contact_resolved`: from the melee system to the systems that move the player and spend the
  swing, once for each contact.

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
| `BossDeath` | `boss_death` | the boss |
| `ConstructHealthUpdate` | `construct_health_update` | by name |
| `StacksChanged` | `stacks_changed` | by name; `Target` and `Owner` from IDs in strings, an empty owner being no entity |
| `ShieldStateChanged` | `visual_pet_shield_state` | by name |
| `AbilityCooldownReduced` | not emitted by combat in any recorded run | no bridge: the port emitting one is a divergence, and a trace in which Rampage's combat emits an unbridged event stops the replay |

`Timestamp`, which every Rampage event carries, has no counterpart in the port. Who an event is sent
to is not compared: the port routes by an option on the event's declaration, which no tick reads.

## Hooks

A Rampage hook is a name and a bag of parameters. The port's is a kind and a typed `HookSpec`. The
recorder writes the parameters as the object ability JSON holds, each under its shortest key.

- **Kind.** The nine dispatch names the port handles map to its `HookKind` constants
  (`applyDamage_hook` to `apply_damage`, and so on: `hookKinds` in `bridge_test.go`). Any other hook
  keeps Rampage's dispatch name as its kind. The port's executor gates, delays and scales such a
  hook like its own and sends it on for the fourteen kinds whose handlers are outside combat
  (`dispatched`, `types.go:84`); any other name it drops, as Rampage's executor drops a name its
  table does not have. What it sends on is compared with Rampage's dispatch, hook for hook. A hook
  in an ability's list is named by type; the type becomes the dispatch name as in
  `MapHookTypeToHookName` (`ability_cast.go:926`).
- **Hooks Rampage's executor answers itself.** Three names in its table are sent to no system
  (`hook_executor_system.go:235`): for a ricochet nothing runs, a reduce-cooldown hook is applied
  in the executor, and for `gainCombatMana_hook` the executor queues a mana credit for the
  combat-move systems. The port sends none of the three on, which matches Rampage's dispatch, and
  does nothing more. `dungeon` raises 22 mana hooks, on the sword's hits; the credit has no
  counterpart in the port and its queue is not in the trace, so it is not compared (see Not
  covered). No recorded run raises either of the other two.
- **Consume-stacks.** Rampage's executor dispatches a consume-stacks hook under the apply-stacks
  kind (`hook_executor_system.go:201`) and marks it with a stack behaviour of `consume`
  (`stack_hook_system.go:76`). The port dispatches it under a kind of its own, `consume_stacks`. A
  dispatched apply-stacks hook that carries the mark is read as the port's kind with no behaviour.
- **Spec.** Each field of `HookSpec` is the parameter of the same meaning (`hookSpec`). A parameter
  the hook does not set is the field's zero value. `Damage` is `damagePerTick` for an apply-DoT hook,
  `Tag` is `dotTagToRemove` for a remove-DoT hook. `TargetSelf` is true when `targetId` names the
  caster and false when it is empty or names the target, as `ResolveTargetEntityID` resolves it
  (`hook_context_resolver.go:328`); a numeric `targetId` must be the context's own target or caster.
  `Tags` are the hook's tags, which Rampage keeps beside the parameters: `Tags` in an ability's
  list, `HookTags` on a context. `LaunchVFXID` is `launchVfxId`, which keeps a spawn-AoE hook off
  the delayed queue on both sides (`hook_executor_system.go:145`; `delayedByExecutor`,
  `systems_combat.go:568`). `SourceAbilityID` is `sourceAbilityId`, the ability an apply-damage
  hook's damage counts for when that is not the hook's own (`apply_damage_hook_system.go:90`;
  `damageSourceAbility`, `systems_damage.go:81`).
- **Expressions.** Rampage lets a number be written as an expression over the hook's context,
  `"$ctx.SourceDamage * 2.5"`, and evaluates it when the handler reads the parameter
  (`hook_utils.go:264`). A `HookSpec` field is a float32, so such a parameter is given as 0, the
  value of a parameter left out. In `arsenal` the parameters are `damage` and `damagePerTick`, over
  `$ctx.SourceDamage` (DIVERGENCES.md, 13).
- **Parameters with no field in `HookSpec`:** `basePowerOnly`, `damageType`, the launch parameters
  of a spawn-AoE hook other than `launchVfxId` (its scale, arc height, distance and timings, which
  the AoE system outside combat reads), and every other parameter of a hook the port does not
  handle. `BlastDamageOnDetonate` has no parameter.
- **Context.** `HookContext` is Rampage's field by field. `SourceKind` is a string in Rampage and a
  number in the port, with a value for each of Rampage's six kinds, `direct`, `projectile`, `aoe`,
  `arc`, `orb` and `laser` (`internal/abilities/events/hook_types.go:28`; `types.go:18`), and for
  the empty kind of an emitter that set none. Any other string stops the replay. `TargetPos` is
  Rampage's three float32 coordinates, `TargetX`, `TargetZ` and `TargetY`, as they are: the port
  holds the same three float32 (`TargetPoint`, `types.go:607`) and the bits are compared.
  `ImpactDirection`, and the fields of `ExtraData` the port has no field for, `SourceDamage` and
  `MeleeActor` among them, are dropped, and what is dropped is not compared. One of them is read
  outside combat by a hook the port sends on. A melee hit sets the impact direction to the swing's
  direction (`manual_melee.go:98`), a projectile's or an AoE's hit to its own, and Rampage's
  knockback handler pushes along it unless the hook asks for a sideways push
  (`apply_knockback_hook_system.go:271`). The 22 knockback hooks of `dungeon` leave the port's
  combat without one, and the oracle has no field to say so with (DIVERGENCES.md, What of
  Rampage's melee the port still leaves out).
- **Kit.** `AbilityKit` is made from an ability instance: `AbilityID`, the critical strike settings,
  the stat-scaling rules (`Scaling`, field for field) and the six hook lists the port has
  (`OnProjectileHit`, `OnMeleeHit`, `OnKill`, `OnCrit`, `OnStackThreshold`, `OnCast`), each from
  Rampage's list of the same name. The ability's own `Tags` and the other lists, `OnArcHit` among
  them, are dropped.

## Stubs

Everything `stubs.go` declares, and where the oracle gets it:

| Stub | |
|---|---|
| `ServerTickRateHz`, `DefaultPierceValue`, the `EntityType*` and `Cause*` strings | constants, the same as Rampage's; strings cross as they are |
| `CollisionCategoryPlayer`, `CollisionCategoryEnemy` | input: Rampage's bits `1<<3` and `1<<4` (`system/collision_categories.go:7`) map to the port's `1<<0` and `1<<1`; any other category is shifted clear of both |
| `Vec2` | input and in/out: a swing's direction on `MeleeContactSignal`, and a thrust's tip on `MeleeHistory`, see State and Messages |
| `Position`, `Velocity`, `PlayerTag`, `DashState`, `LevelUpMode`, `PetShield`, `PlayerWildcards`, `DownedState`, `LastHit`, `Metric`, `EnemyTag`, `EnemyStats`, `BossMetadata`, `ConstructTag`, `RoomBound`, `MobAbilityState`, `AoEZone` | input rows, see State |
| `GamePhase`, `DebugFlags`, `ActiveContacts` (`ContactPair`) | input singletons, see State |
| `PhysicsQuery` | input: the oracle answers both queries from what Rampage's physics answered, see Physics |
| `ProjectileStub`, `ProjectileResolvedSink` | the port's stand-in receiver for `ProjectileDamageResolvedSignal`. The oracle's sink receives every signal instead, and the signal is compared as an output |
| `WildcardStat`, `DamageMultiplierFor`, `EffectivePlayerDamageMultiplier`, `Contains` | logic on stubs, exercised through the systems that call it |

One field of the port's signals has no field in Rampage's event: `BossDeathSignal.Featured`.
Messages says what the oracle expects in it.

Every field of a stub has a source in Rampage. The three delivery buckets of `PlayerWildcards` are
Rampage's, projectile, AoE and arc (`deliveryMultiplier`,
`internal/player/components/wildcards.go:156`; `DamageMultiplierFor`, `stubs.go:167`): a damage's
`SourceKind` picks one, and an orb, a laser, a direct hit and a hit with no kind have none on
either side.

## Physics

Of Rampage's 31 combat systems only the melee system asks physics anything. The port's asks through
`PhysicsQuery`: `OverlapAABB`, which bodies a box holds, and `WallBlocksLOS`, whether a wall stands
between two points. What physics answered is an input, as a row written outside combat is.

The recorder is built against a copy of the physics plugin that reports every query it answers
(`testdata/recorder/physics2d_observer.patch`; the plugin's code is otherwise as released, and a
run recorded with it is the run the stock plugin gives, which the recorder's README shows). Each
query of a combat system goes into its segment with the request, whole, and the answer: for
`OverlapAABB` the box, the filter and the entities; for `CircleSweep` the two ends, the radius, the
filter and whether it hit. A query is so named by the system that made it, its kind, its arguments
and its place in the system's order.

The oracle answers the port from them (`melee_test.go`):

- The port's `OverlapAABB(box)` is Rampage's `OverlapAABB` of the same box, with Rampage's own
  filter for enemies, sensors included. The port's `WallBlocksLOS(a, b)` is Rampage's `CircleSweep`
  from `a` to `b` with the radius, 0.01, and the filter, obstacles, that its melee system sweeps
  with. "The same" is the same four numbers bit for bit.
- A query the port makes is matched to the first query of that kind and those numbers that Rampage's
  melee system made in the tick and the port has not yet used, and gets its answer. Entities are
  mapped as everywhere else.
- **A query of the port that Rampage did not make in the tick is a divergence**, `physics <query>
  (asked only by the port)`, and is answered as an empty world would: no body in the box, no wall on
  the line. The oracle has nothing better to give, and the finding says the answer was made up.
- **A query of Rampage's that the port did not make is a divergence** too: `physics <kind> (asked
  only by Rampage)`. So is a query the port made earlier than one Rampage made before it: `physics
  queries (order)`.
- A query of Rampage's with another filter or radius than the two above would be one the port's
  interface cannot ask. No recorded run has one, and it would be reported as asked only by Rampage.

Both sides ask in the same order (Rampage's melee `system.go:132` and `:192`; `systems_melee.go:65`
and `:88`): for each contact one overlap, of the square of the reach about the player or, for a
thrust, of the box round the tip's path; then one sweep for each enemy in the box that is alive,
not yet hit by the swing and touched by the move's shape, the enemies sorted by entity number. Each
side sorts by its own numbers, which need not rank two enemies alike (forced difference 1). Where
they ranked two enemies of one box otherwise, the oracle would report `physics queries (order)` and
the swing's hooks in another order, and that would be the numbering's doing, not the port's. No
recorded tick has it.

In `dungeon` Rampage's melee system makes 96 overlap queries and 31 sweeps, and the port makes the
same 127, in the same order, in every tick: the gate lists no `physics` line. No sweep meets a
wall, so a swing a wall blocks is not exercised: see Not covered.

## Differences that are forced

Each of these is a place where the two sides cannot hold the same bytes, and what the oracle does
about it.

1. **Entity numbers.** Rampage's entity ID is a uint32, and a freed ID goes to the next entity
   created. The port's is an index and a generation. The oracle keeps a map from each life of a
   Rampage ID to a port entity, and compares every entity field by the Rampage ID the port entity
   stands for. A reference Rampage still holds to a dead entity's ID and the port's reference to
   its own dead entity are therefore equal. An ID outside the boundary (a projectile) gets a port
   entity with no rows to stand for it. Rampage's two stale-reference systems go further: in a hook
   that waits on the delayed queue they replace a reference to an entity that has died by
   `MaxUint32` (`spawnserial.Gone`), so that the ID's next holder is not taken for it. The port has
   no such systems and needs none; its queue keeps the dead entity. The oracle reads `MaxUint32` as
   a dead entity of the port and takes it as equal to any dead entity of the port, and to no live
   one.
2. **Entity numbers in strings.** Both sides build IDs out of entity numbers: `hp_<tick>_<seq>_<entity>`,
   `burning_<entity>`. In a string of the port, a number between underscores that is the value of a
   port entity the oracle knows is read as that entity's Rampage ID (`readEntities`). Numbers below
   2^32 are never read so: they are ticks and counts.
3. **The critical strike roll.** Both seed it with the tick and the entity IDs of caster, target
   and source DoT (`internal/abilities/systems/critical_strike.go:40`; `critTiers`, `math.go:289`). With other entity numbers
   the port rolls other seeds. When a hit whose chance has a fraction comes out as a critical strike
   on one side only, the oracle lists the tick under `forced: critical strike roll` and judges it
   in part (`roll_test.go`). Nothing that ran before the damage system can depend on the roll, so
   all of that is compared. From the damage system on, the roll's outcome reaches the hit's target
   and its source's counters, and this is left out, no more:
   - the target's rows in the tables the port's systems write from the damage system on, which are
     read off those systems' handles: `Health`, `LastHit`, `PetShield`, `MobAbilityState`,
     `RoomBound`, `ConstructTag`, `Metric`, `DashState`, `DownedState`, `Velocity`, and
     `AbilityRuntime` since the damage system starts an exploding mob's fuse ability. A target has
     no `AbilityRuntime` row: the row is the ability's, a child of the mob, and is judged while the
     mob lives. So a roll that decided whether a blow lit a fuse would be reported on the fuse
     ability's phase; no recorded roll does (in `arsenal` at tick 350 the blow lights it either
     way);
   - the source's `Metric` row;
   - when the target is dead after the tick on either side, whether the target and what belongs to
     it (its DoTs, buffs and abilities) are alive, and so their rows;
   - the items that name the target in the signals and events those systems send, and in the
     health intent queue; and in the delayed queue the target's on-crit and on-kill hooks and its
     death.

   Everything else in the tick is judged: every other entity and row, the target's other rows while
   it lives, the other waiting hooks, the physics queries, and in full the hooks and damage requests
   sent before the damage system ran. A consequence of a roll that this does not name is reported,
   not hidden. One thing is not covered: a row a system outside combat overwrites after the damage
   system, in the same tick, is checked as it is overwritten, before the roll is known, and is not
   left out; no recorded roll tick has one. `TestCriticalStrikeRoll` covers the roll itself: it
   gives the port's roll function Rampage's own IDs for every damage in the traces and requires
   Rampage's outcome. A gate written before roll ticks were judged in part calls them `unjudged` in
   its summary line; the count is of the same ticks, and `TestParity` reads the two words alike.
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
   their target: the port finds them through the parent and destroys them with it (`combat_test.go:757`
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

Every one of Rampage's 31 combat systems now acts in at least one of the four runs (DIVERGENCES.md,
What acts now). What the runs still do not reach:

- **A wall between a swing and its target.** None of the 31 sweeps of `dungeon` meets a wall, so the
  answer Rampage recorded is each time the one an empty world gives. That the port asks about a
  wall where Rampage does is checked; what it does when the answer is yes is not: a port that
  ignored the answer passes all four gates.
- **Melee moves other than the four recorded.** `dungeon` has the sword's two moves, `advance` and
  `return`, both arcs of the one ability `manual_sword`, and the spear's `jab` and `lunge`, both
  thrusts and each an ability of its own: 96 contacts, which the port resolves as Rampage does from
  the query to the hooks, in every tick. Within them an arc reaches a target that only the sector's
  edge touches, and a thrust sweeps on from the tip its last contact left; a port without either
  fails the gate. No charged, aerial or spinning move, no pattern other than the two, and no
  move whose hit hooks do more than damage, knock back and credit mana.
- **What a Combat Dungeon doubles, beyond a melee hit on a mob.** Every damage a player deals in
  `dungeon` is a melee hit on an ordinary enemy. The doubling of a player's DoT or of a hook that
  follows a kill, and of a hit on a boss or a construct, is read in the source only: a port that
  doubled for enemies alone passes all four gates.
- **What Rampage's melee does besides finding hits.** When a swing is first bound to its ability
  Rampage runs the ability's pre-cast and cast hooks once (`BindManualStrike`,
  `internal/abilities/systems/manual_melee.go:24`); the recorded moves have none, and the port's
  melee system raises `OnMeleeHit` hooks only. The mana a hit credits is not compared (see Hooks).
  A swing of sequence 0 that starts from `LegacyHits`, a history moved off the actor entity, and a
  history dropped because the floor changed under it (`system.go:75`) do not occur: the two
  histories of `dungeon` end when their players leave.
- **A wildcard.** No recorded player holds one: every multiplier of `PlayerWildcards` is 0 in all
  four runs, the focus wildcard lane T added among them, so the three delivery buckets, the arc's
  among them, are read in the source only.
- **A featured boss.** `BossMetadata.Featured` is recorded and false for the one boss.
- **A pet that casts a hook.** The one pet, in `arsenal`, is a shield. Rampage scales a combat pet's
  hooks from its owner's stats, and the port has no pet to find the owner by.
- **Tower mode.** `GamePhase.TowerMode` is false on every tick of all four runs: `dungeon` is a
  Combat Dungeon, not the Challenge Tower. A full run of the tower was recorded (2000 ticks) and is
  not checked in: its first 500 ticks fire no combat system `coop` does not.
- **A construct a mob raises.** No mob or boss of the shipped data spawns a construct, so the one
  in `arsenal` is raised by a spawn event the recorder sends itself, as the hook system would. From
  there on it is Rampage's: players' shots find it, the damage system hurts and kills it.
- **`AbilityCooldownReduced`.** No recorded run has Rampage's combat send it.
- **Replies.** The port answers a refused command with a rejection; Rampage logs and drops it. The
  reply is not compared. That the refused command changed nothing is.
