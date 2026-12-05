# Divergences

What the oracle found when it replayed the two recorded runs through the combat port at
`278c1ab6`. Rampage paths are relative to `shards/gameplay` at `5a9f8988`; port paths to
`pkg/next/examples/rampage/combat`. BOUNDARY.md says what is compared and how.

The numbers, from `go test -v ./pkg/next/examples/rampage/combat/parity/`:

| Run | Ticks | Port left to itself | Port resynced after every tick |
|---|---|---|---|
| `coop` | 1199 | 81 match exactly, first divergence at tick 62 | 1176 match exactly, 20 diverge, 3 unjudged (critical strike roll) |
| `combat-commands` | 699 | 81 match exactly, first divergence at tick 62 | 681 match exactly, 18 diverge, 0 unjudged |

A tick matches exactly when, after it, the port and Rampage agree on which entities are alive, on
every row of the port's 29 tables, its five singletons and its queue, and on every signal and client
event sent in the tick, in order, floats bit for bit. Left to itself the port never recovers from
its first divergence, because a wrong DoT heals a wrong amount on every later tick. Resynced, each
tick is judged from Rampage's state, and the list below is what remains.

There are five real divergences, one difference of entity lifetime that follows from how the oracle
builds entities, and one forced difference. The port is not changed here.

The port has been changed since: divergences 1 to 4 and the delayed hook's due tick are fixed, and
the numbers above are the ones before the fixes. [Kept on purpose](#kept-on-purpose) has the
numbers after them and what the gate files of the two runs still list.

Two more runs were then recorded, `dungeon` and `arsenal`, to make melee and the systems that had
done nothing in the first two act. [The second pass](#the-second-pass-melee-and-the-idle-systems)
has what the oracle found in them: divergences 8 to 16, against the port at `21075b2b`.

Those were fixed in the port in turn, all but 13. [Still open](#still-open), at the end, has the
fixes, the numbers after them and what the four gate files still list.

## 1. Power and potency baselines are 100, Rampage's are 500

- **First tick:** 86 in both runs. 17 ticks in `coop`, 7 in `combat-commands`.
- **Decoded:** `ApplyDamageSignal[0].Damage: Rampage 16.5, port 55.5`. A rifle hit with
  `damage 16.5` and `powerModifier 9.75` from a player with 500 Power.
- **Rampage:** `internal/abilities/systems/hook_utils.go:35`, `const PowerForBaseDamage float32 = 500`,
  read at `apply_damage_helpers.go:131`. At 500 Power the stat term is 0 and the hit is 16.5.
- **Port:** `math.go:14`, `PowerForBaseDamage float32 = 100.0`, read at `math.go:285`. At 500 Power
  the stat term is `9.75 * (500-100)/100 = 39`.
- **Reading:** Rampage is right; the port's comment says the constants mirror `stat_scaling.go`, and
  they do not. `math.go:15` has the same wrong value for `PotencyForBaseEffect` (Rampage
  `hook_utils.go:43`, read at `apply_dot_hook_system.go:301`; port `systems_status.go:1078`). No DoT
  in the recorded runs has a potency, so the oracle did not see that one fire.
- **Checked:** with that one constant set to 500 through `go test -overlay`, every field below
  stops diverging and nothing new does. The resynced replay goes from 1176 to 1193 matching ticks in
  `coop` and from 681 to 688 in `combat-commands`; left to itself the port goes from 81 matching
  ticks to 489 and 468.
- **Everything downstream of the damage in the same tick is this divergence:** the amount, effective
  amount and overkill on `DamageAppliedSignal`, the damage on `DamageApplied` and
  `EnemyHealthUpdate`, `Metric.DamageDealt` and `Metric.BossDamageDealt`, the boss's `Health.HP` and
  `BossHealthUpdate`. On four ticks of each run the extra damage kills an enemy Rampage left alive,
  which adds an `EnemyDeathSignal`, a queued death in `DelayedQueue.Deaths`, `Metric.MobsDefeated`,
  an `EnemyHealthUpdate.HP` of 0, and an enemy the port destroyed (`entity EnemyTag (only in
  Rampage)`).

## 2. The hook executor does not scale tagged parameters by the owner's stats

- **First tick:** 62 in both runs; again at 961 in `coop`.
- **Decoded:** `DispatchedHookSignal[0].Context.Spec.Damage: Rampage -120, port -80`, then
  `DoT#56.DamagePerTick: Rampage -120, port -80`. The heal aura's apply-DoT hook is authored at
  `damagePerTick -80` and tagged `active_healing`.
- **Rampage:** `internal/abilities/systems/hook_executor_system.go:78`,
  `hookContext = scaleHookContextForCurrentOwner(w, hookContext)`, defined at `stat_scaling.go:19`.
  Before dispatch, a hook whose tags match one of the ability's scaling rules has the rule's target
  parameter rescaled from the caster's current stats.
- **Port:** `systems_combat.go:473` dispatches the context as it arrived.
- **Reading:** Rampage is right, and the port cannot do it as its types stand: `HookContext` has no
  hook tags and `AbilityKit` has no scaling rules (`types.go`), so the two things the rule needs do
  not cross the boundary. The bridge drops them for that reason (BOUNDARY.md, Hooks). Fixing this
  means adding both to the port's types and to the bridge.

## 3. A stun's length is rounded, Rampage truncates it

- **First tick:** 440 in `combat-commands`. Not reached in `coop`.
- **Decoded:** `Stunned#53.UntilTick: Rampage 446, port 447`, for a stun of 0.33 seconds applied at
  tick 440. Stuns of 1.5 and 1 second, at ticks 120 and 280, agree.
- **Rampage:** `internal/abilities/systems/apply_stun_hook_system.go:32`,
  `durationTicks = uint64(duration * float32(gamesystem.ServerTickRateHz))`: 6.6 becomes 6.
- **Port:** `systems_status.go:76`, `SecondsToTicks(ctx.Spec.DurationSec)`, which rounds to nearest
  and never returns less than 1 (`math.go:118`): 6.6 becomes 7.
- **Reading:** Rampage's truncation is what ships, so the port is wrong for parity. Which is better
  is a design question: Rampage's other durations go through its own `SecondsToTicks`
  (`apply_dot_hook_system.go:147`), and the stun is the odd one out.

## 4. Status effect IDs are built in another order

- **First tick:** 120 in `combat-commands`. Not reached in `coop`.
- **Decoded:** `Stunned#53.EffectID: Rampage "se_120_53_inflict_stunned_1", port
  "inflict_stunned_53_120_1"` (the port's entity number read as Rampage's, BOUNDARY.md forced
  difference 2). The same ID is the tag of a buff the command applies, with `status_slowed_` before it.
- **Rampage:** `internal/abilities/systems/status_effects.go:67`,
  `fmt.Sprintf("se_%d_%s_%s_%s_%d", w.TickHeight(), target, site, kind, *seq)`.
- **Port:** `systems_combat.go:146`, `fmt.Sprintf("inflict_%s_%d_%d_%d", kind, uint64(target), uint64(t.Number), seq)`.
- **Reading:** the ID goes to clients in `StatusEffectApplied` and `StatusEffectRemoved`, which pair
  up by it, so any format works as long as both events use the same one, and the port's do. It is a
  difference in what clients see, not in behaviour. Match Rampage's format if a client parses it.
- **Gate fields:** `Stunned.EffectID`, `Buff.Tag`, `DispatchedHookSignal.Context.Spec.EffectID` and
  `.Tag`, `StatusEffectApplied.EffectID`, `SpeedBoostApplied.Tag`.

## 5. The burning command sends one `StatusEffectApplied`, Rampage sends two

- **First tick:** 150 in `combat-commands`; again at 170 and 260. Not reached in `coop`.
- **Decoded:** `Rampage sent 4 [{EffectID:"se_150_53_inflict_burning_1" Target:#53 ...}
  {EffectID:"se_150_58_inflict_burning_2" Target:#58 ...} {EffectID:"burning_54" Target:#53 ...}
  {EffectID:"burning_55" Target:#58 ...}], port 2`: the port sends the two `burning_<dot>` events only.
- **Rampage:** `internal/abilities/systems/inflict_status_effect_command_system.go:245`. After it
  dispatches the apply-DoT hook the command system broadcasts `StatusEffectApplied` under the
  command's own effect ID. `ApplyDotHookSystem` then broadcasts another under the DoT's.
- **Port:** `systems_combat.go:228` dispatches the hook and sends nothing; `systems_status.go:1096`
  sends the DoT's event.
- **Reading:** the port is probably right and Rampage has a leak. `StatusEffectRemoved` at tick 191
  names `burning_54` on both sides. All six `se_..._inflict_burning_...` IDs Rampage applies in the
  run (ticks 150, 170, 260) are never removed in its 700 ticks, though the DoTs last two and three
  seconds; every `burning_<dot>` ID is. A client that tracks effects by ID keeps Rampage's first
  event. Worth a decision by whoever owns the client before the port copies it.

## 6. An owner destroyed outside combat takes its abilities with it one tick early

- **First tick:** 600 in `coop`, only there.
- **Decoded:** `entity #61 is alive in Rampage and not in the port`, and twelve more ability
  instances.
- **What happens:** at tick 600 the run's debug command clears every enemy. Rampage's command
  destroys the enemies and leaves their ability instances, which `AbilityCooldownSystem` finds
  ownerless and destroys on tick 601 (`internal/abilities/systems/ability_cooldown_system.go:59`).
  In the port an ability is a child of its owner and dies with it.
- **This depends on a choice the oracle makes.** The destroy comes from outside combat, so it is the
  oracle that destroys the port's enemies, and the instances go with them because the oracle spawned
  them as children. It did so because the port expects it: `combat_test.go:744` builds abilities
  with `SpawnChild`, and `EnemyCleanupSystem` (`systems_combat.go:1000`) destroys only the enemy,
  relying on the cascade where Rampage destroys the instances by hand at the destroy site
  (`system/ability_instance_cleanup.go`). Spawned as roots instead, tick 600 would match, and an
  enemy with abilities that dies inside combat would leave them behind in the port. The oracle has
  not been run that way.
- **Reading:** the port's lifetime is the better one. Rampage's own comment in
  `ability_instance_cleanup.go` calls the surviving instance a hazard. Nothing in combat reads the
  instances in the tick between. Keep it listed, do not fix.

## 7. Forced: the critical strike roll

- **Ticks:** 530, 799 and 1080 in `coop`. None in `combat-commands`.
- **What happens:** Rampage rolled a critical strike on a rifle hit with a 10% chance; the port,
  whose entities have other numbers, rolled none. The roll is seeded with entity IDs on both sides
  (`internal/abilities/systems/critical_strike.go:40`; `math.go:188`).
- **The port does roll.** Three ticks unjudged, all of them Rampage's critical strikes and none the
  port's, is also what a port that never rolled would give. With the port's roll made to succeed
  always (`math.go:191` through `go test -overlay`), the unjudged ticks go from 3 to 17 in `coop` and
  from 0 to 7 in `combat-commands`: the 20 and 7 hits that roll, less the three Rampage won.
- **Reading:** neither is wrong. The oracle records the tick as unjudged and resyncs.
  `TestCriticalStrikeRoll` gives the port's roll function Rampage's own IDs for every damage
  Rampage marked eligible among the 81 in the two traces, 27 of which roll, and gets Rampage's
  outcome every time, the three critical strikes included. If the port must reproduce a recorded match roll for roll, it needs entity numbers that
  match Rampage's, which is a question for the engine and not for combat.
- **Since the second pass** such a tick is judged in part, not left out: what the roll's outcome
  reaches is excluded and the rest of the tick is compared (`roll_test.go` says exactly what; so
  does BOUNDARY.md, forced difference 3). The same three ticks of `coop` are listed, and nothing
  else differs in them. Over the four runs `TestCriticalStrikeRoll` now checks 272 resolved damages,
  99 of which roll, 24 of them critical strikes. The figures above for a roll made to succeed
  always are unchanged: 17 and 7 ticks more are listed under the roll.

## What Rampage's combat sends that the port has no place for

The oracle cannot report these as divergences, because the port has no type or field to compare.
They are outputs of Rampage's combat all the same.

- **`player_downed_system`.** `PlayerHealthSystem` sends this system event to systems outside
  combat when a player goes down (tick 400 of `combat-commands`). The port sends the client event
  `PlayerDowned` and has no signal another module could receive.
- **Fields of client events.** Every Rampage event carries `Timestamp`. `health_update` carries
  `HpPercent`; `enemy_death` carries `KilledBy`; `damage_applied` carries `PowerModifier`;
  `status_effect_applied` carries `VfxID` and `ParentVfxToTarget`; `vfx_spawned` carries an instance
  ID, a direction, a scale and a duration. The port's events have none of these.

## Read in the source, not reached by a recorded run

These are not findings of the oracle. They are places where the two sources differ and no recorded
tick exercises the difference.

- **A delayed hook's due tick.** Rampage stamps `ExecuteAt` in milliseconds and fires at the first
  tick at or after it, so a delay of 1.42 seconds is 29 ticks. The port adds
  `SecondsToTicks(delay)` (`systems_combat.go:464`), which rounds to 28. Every delay in the two runs
  is a whole number of ticks.
- **Arc damage.** Rampage's wildcards scale arc damage by `ArcMultiplier`
  (`internal/player/components/wildcards.go:163`). The port has `SourceKindMelee` and
  `MeleeDamageMultiplier` and no arc (`stubs.go`, `DamageMultiplierFor`). The `dungeon` run now
  reaches the kind itself, which is divergence 9; no recorded player holds an arc wildcard, so the
  multiplier is still read in the source only.

## Gate fields by divergence

| Divergence | Fields in the gate files |
|---|---|
| 1 | `signal ApplyDamageSignal.Damage`; `signal DamageAppliedSignal.Amount`, `.EffectiveAmount`, `.OverkillAmount`; `event DamageApplied.Damage`; `event EnemyHealthUpdate.Damage`, `.HP`; `event BossHealthUpdate.CurrentHP`, `.Change`; `state Metric.DamageDealt`, `.BossDamageDealt`, `.MobsDefeated`; `state Health.HP`; `state DelayedQueue.Deaths (count)`; `signal EnemyDeathSignal (count)`; `entity EnemyTag (only in Rampage)` |
| 2 | `signal DispatchedHookSignal.Context.Spec.Damage`; `state DoT.DamagePerTick` |
| 3 | `state Stunned.UntilTick` |
| 4 | `state Stunned.EffectID`; `state Buff.Tag`; `signal DispatchedHookSignal.Context.Spec.EffectID`, `.Tag`; `event StatusEffectApplied.EffectID`; `event SpeedBoostApplied.Tag` |
| 5 | `event StatusEffectApplied (count)` |
| 6 | `entity AbilityInstance (only in Rampage)` |
| 7 | `forced: critical strike roll` |

## Kept on purpose

Divergences 1 to 4 were then fixed in the port, to match Rampage: the two baselines are 500
(`math.go`), the hook executor rescales tagged parameters from the owner's stats before it
dispatches (`scaling.go`, `HookExecutorSystem.scaleForCurrentOwner`), a stun's length is truncated
(`systems_status.go`), and a status effect ID is `se_<tick>_<target>_<site>_<kind>_<n>`
(`nextStatusEffectID` in `math.go`). The delayed hook's due tick, read in the source above, is fixed
too (`delayTicks` in `math.go`). The bridge now feeds hook tags, scaling rules, the focus wildcard
and the player's level from the trace. One part of the scaling step is not in the port: Rampage
scales a combat pet's hooks from the stats of the pet's owner (`stat_scaling.go:118`), and the port
has no pet component to find the owner by. No recorded run has a pet that casts a hook: the one pet,
in `arsenal`, is a shield.

| Run | Ticks | Port left to itself | Port resynced after every tick |
|---|---|---|---|
| `coop` | 1199 | 549 match exactly (was 81), first divergence at tick 530 | 1195 match exactly (was 1176), 1 diverges, 3 unjudged (critical strike roll) |
| `combat-commands` | 699 | 696 match exactly (was 81), first divergence at tick 150 | 696 match exactly (was 681), 3 diverge, 0 unjudged |

The gate files list three fields. Each stays, and the port is not to be changed for it:

| Gate line | Run and ticks | Divergence | Why it stays |
|---|---|---|---|
| `event StatusEffectApplied (count)` | `combat-commands` 150, 170, 260 | 5 | Rampage's burning command sends a second `StatusEffectApplied` under an effect ID that nothing ever removes, which reads as a leak on Rampage's side. The port sends the DoT's event only, the one a `StatusEffectRemoved` later answers. |
| `entity AbilityInstance (only in Rampage)` | `coop` 600 | 6 | Forced by the plan's destroy cascade: an ability instance is a child of its owner and is destroyed with it, one tick before Rampage's cooldown system finds it ownerless. |
| `forced: critical strike roll` | `coop` 530, 799, 1080 | 7 | Forced: the roll is seeded with entity IDs, which differ between Rampage and the port. `TestCriticalStrikeRoll` checks the roll itself with Rampage's IDs. |

## The second pass: melee and the idle systems

The first two runs never swung a melee weapon, and nine of Rampage's combat systems did nothing in
them. Two more runs were scripted in the recorder to make them act, and all four traces now record
what physics answered to combat (BOUNDARY.md, Physics). The port is at `21075b2b`, Rampage still at
`5a9f8988`. Nothing in the port is changed here.

- `dungeon` is a Combat Dungeon match, the one mode in which players attack by hand: alice swings
  a sword (an arc), bob a sword and then a spear (a thrust).
- `arsenal` is a co-op match with debug commands: weapons and upgrades that stack, rend, burn and
  hook a kill and a critical strike; a pet with a shield; exploding mobs; a hostile construct; a boss
  killed by damage; and a player who leaves while his hooks wait in the queue.

| Run | Ticks | Port left to itself | Port resynced after every tick |
|---|---|---|---|
| `coop` | 1199 | 549 match exactly, first divergence at tick 530 | 1195 match exactly, 1 diverges, 3 judged in part (critical strike roll) |
| `combat-commands` | 699 | 696 match exactly, first divergence at tick 150 | 696 match exactly, 3 diverge, 0 judged in part |
| `dungeon` | 319 | 107 match exactly, first divergence at tick 108 | 252 match exactly, 67 diverge, 0 judged in part |
| `arsenal` | 479 | 151 match exactly, first divergence at tick 39 | 431 match exactly, 34 diverge, 14 judged in part, 2 of which diverge in what was judged |

The gates of `coop` and `combat-commands` are the files lane T wrote, byte for byte. Their traces
were recorded again, because the trace format changed, and they still pass.

### What acts now

Each of the nine systems the first report listed as idle, with the first tick at which Rampage's
does something and what the port does there:

| Rampage system | Run, first tick | Rampage's act | Port |
|---|---|---|---|
| `melee.ContactSystem` | `dungeon` 108 | resolves a sword's contact: 96 overlap and 31 sweep queries in the run, 75 hooks | diverges: 8 to 11 |
| `DelayedEventQueuePreSpawnStaleRefsSystem` | `arsenal` 420, `dungeon` 300 | forgets a player who left in the hooks he had queued | has no such system and matches: its queue holds the dead entity, which the oracle reads as Rampage's forgotten reference |
| `StackExpirySystem` | `arsenal` 262 | expires Overload stacks eight seconds after the last hit | matches |
| `RendHookSystem` | `arsenal` 118, 139 | marks a mob on Windbiter's way out, and on its way back detonates the mark | matches, the detonation on a tick judged in part |
| `StackHookSystem` | `arsenal` 40 | applies stacks; from 182 a threshold spends them and queues the payoff | matches; the payoff's damage, a tick later, is 13 |
| `RemoveStatusEffectHookSystem` | `arsenal` 62 | the heal aura takes a slow off each player | matches |
| `MobFuseDetonationSystem` | `arsenal` 390, 458 | a lit fuse runs out and the mob dies | matches |
| `MobDeathExplosionSystem` | `arsenal` 390, 458 | queues the blast | diverges: 10, 15 |
| `DelayedEventQueueStaleRefsSystem` | `arsenal` 90 | forgets a dead mob in a queued on-kill hook | has no such system and matches, as above |

And what the lead's list named beside them, all in `arsenal`:

| Behaviour | First tick | Port |
|---|---|---|
| An on-kill hook is raised | 90, dispatched 91 | matches but for 10 |
| An on-crit hook is raised (a chance of 1, so nothing rolls) | 242, dispatched 243 | matches but for 10 and 13 |
| A construct takes damage, and dies of it | 152 to 244 | matches |
| A pet's shield absorbs a hit | 200 | matches |
| A boss dies to damage | 341 | matches but for 10 |
| A killing blow lights an exploding mob's fuse | 350, 418 | diverges: 16 |

### 8. Combat Dungeon damage: the port never doubles it

- **First tick:** 108 in `dungeon`, and every tick of the run in which a player's hit lands.
- **Decoded:** `ApplyDamageSignal[0].ManualAttack: Rampage true, port false`, then
  `DamageAppliedSignal[0].Amount: Rampage 24, port 12`.
- **Rampage:** `internal/abilities/systems/damage_processing.go:50`. A damage whose caster is a
  player of a Combat Dungeon (`IsManualPlayer`, `internal/combatmove/query/query.go:25`) and whose
  target is an enemy, a boss or a construct is multiplied by `DamageMultiplier`, which is 2.0
  (`internal/combatmove/components/state.go:23`).
- **Port:** `systems_damage.go:148` multiplies by `manualAttackDamageMult`, which is 1.25
  (`systems_damage.go:13`), when `ApplyDamageSignal.ManualAttack` is set (`types.go:691`).
- **Reading:** two things are wrong, and the run shows the first. No system of the port sets the
  flag, so the port deals the damage once where Rampage deals it twice. And were it set, 1.25 is not
  2.0. Rampage decides by caster and mode, not by hit, so the fact is an input of the damage
  system, not of each emitter: the oracle gives it as the flag on every damage it feeds or expects
  (BOUNDARY.md, Messages), and the port would be better served by reading the mode where it reads
  `GamePhase`.
- **Downstream in the same tick:** the amounts on `DamageAppliedSignal`, `DamageApplied` and
  `EnemyHealthUpdate`, `Health.HP`, `Metric.DamageDealt`; and at tick 124 a mob Rampage killed and
  the port did not (`entity EnemyTag (only in the port)`, `Metric.MobsDefeated`, the queued death,
  `EnemyDeathSignal (count)`, `DamageAppliedSignal.OverkillAmount`).

### 9. A melee hit carries the move's delivery kind; the port calls every one melee

- **First tick:** 108 in `dungeon`.
- **Decoded:** `ExecuteHookSignal[0].Context.SourceKind: Rampage 0, port 2`: unknown against
  `SourceKindMelee`. Rampage's value is `arc` for the sword and `direct` for the spear's jab, kinds
  the port has no value for, which is why they read as unknown.
- **Rampage:** `internal/abilities/systems/manual_melee.go:101`, `SourceKind: c.Move.SourceKind`.
  Its kinds are `direct`, `projectile`, `aoe`, `arc`, `orb` and `laser`
  (`internal/abilities/events/hook_types.go:28`); there is no melee kind.
- **Port:** `systems_combat.go:962`, `SourceKind: SourceKindMelee`.
- **Reading:** the kind picks the wildcard that scales the damage: `ArcMultiplier` in Rampage
  (`internal/player/components/wildcards.go:163`), `MeleeDamageMultiplier` in the port
  (`stubs.go:167`). No player of the run holds a wildcard, so no damage differs for it here. The
  port needs the move's kind on `MeleeContactSignal` and the kinds Rampage has.
- **Gate fields:** `SourceKind` on `ExecuteHookSignal.Context`, `DispatchedHookSignal.Context` and
  `ApplyDamageSignal`.

### 10. A hook the port raises holds its target's place in float64; Rampage's holds float32

- **First tick:** 108 in `dungeon` (a melee hit), 90 in `arsenal` (an on-kill hook).
- **Decoded:** `ExecuteHookSignal[0].Context.TargetPos.X: Rampage -8.483366012573242, port
  -8.483365544673019`; in `arsenal`, `DelayedQueue.Hooks[0].Context.TargetPos.X: Rampage
  -1.714769721031189, port -1.7147697333069432`.
- **Rampage:** `HookContext.TargetX`, `TargetY` and `TargetZ` are float32
  (`internal/abilities/events/hook_types.go:137`). The melee hit narrows the enemy's position
  (`manual_melee.go:97`), the on-kill and on-crit hooks take float32 coordinates
  (`damage_processing.go:602`, `:763`), the death explosion narrows the death's
  (`internal/enemies/systems/enemy_explosion.go:189`).
- **Port:** `HookContext.TargetPos` is a `Position` of float64 (`types.go:587`), filled with the
  entity's position as it is: `systems_combat.go:955` (melee), `systems_damage.go:623` (on-kill),
  `:669` (on-crit), `systems_combat.go:1048` (death explosion).
- **Reading:** the port is the more exact, and is not what Rampage does. The place goes out of
  combat with the hook, to whatever spawns the blast or the projectile there, so the last bits reach
  systems the port does not own. Whether that matters is the lead's call: BOUNDARY.md treats the
  float32 a client event carries as a forced difference (11) and compares after narrowing, and the
  same could be done here; it is listed as a divergence because a hook is not presentation.
- **Gate fields:** `TargetPos.X` and `.Y` on `ExecuteHookSignal.Context`,
  `DispatchedHookSignal.Context` and `DelayedQueue.Hooks.Context`.

### 11. The melee system sweeps a circle for every move; Rampage sweeps the move's shape

- **First tick:** 153 in `dungeon` for a thrust, 212 for an arc.
- **Decoded, thrust** (numbers shortened here): `the port's melee system asked OverlapAABB(-14.70,
  18.79, -10.70, 22.79), which Rampage's did not ask in this tick; Rampage asked OverlapAABB(-12.85,
  20.64, -12.55, 20.94)`.
  The port gets no answer to a question Rampage did not ask (BOUNDARY.md, Physics), finds no
  candidate, and at tick 155 misses the hit Rampage lands: `MeleeHistory#157.Targets: Rampage 1
  [#213], port 0 []`.
- **Decoded, arc:** `the port's melee system asked WallBlocksLOS(-13.99, 17.12, -11.53, 15.17), which
  Rampage's did not ask in this tick`, and the port hits and kills a mob Rampage left alone
  (`entity EnemyTag (only in Rampage)` at 212 and 213). The mob is 3.13 from the player, inside the
  sword's reach of 4, and 69 degrees off the swing's direction, outside its sector of 110 degrees.
- **Rampage:** `internal/melee/internal/systems/system.go:194` asks for the box round the tip's
  path for a thrust and the box of the reach for an arc; `system.go:141` then keeps a candidate only
  if the move's shape touches it (`pattern.go:37`): inside the sector for an arc, within the
  spear's radius of the tip's path for a thrust.
- **Port:** `systems_combat.go:896` asks for the box of the reach whatever the move, and
  `systems_combat.go:939` keeps a candidate within reach plus its radius. `MeleeContactSignal`
  (`types.go:761`) has an origin and a reach and nothing else of the shape: no direction, no
  pattern, no arc, no tip.
- **Reading:** Rampage is right, and the port cannot follow as its signal stands. A sword in the
  port hits all round the player; a spear, with its reach of 2, hits in a circle where Rampage's
  hits along a line. The signal needs the move's pattern, direction, arc, radius and the two ends of
  the tip's path, and the history the tip's last place.
- **Gate fields:** the four `physics` lines; `MeleeHistory.Targets (count)`; the counts of
  `ExecuteHookSignal`, `DispatchedHookSignal`, `ApplyDamageSignal`, `DamageAppliedSignal`,
  `DamageApplied` and `EnemyHealthUpdate`; at 212 and 213 `entity EnemyTag (only in Rampage)`,
  `Metric.MobsDefeated`, the queued death and `EnemyDeathSignal (count)`.

### 12. The executor delays an AoE that has a launch effect; Rampage's does not

- **First tick:** 39 in `arsenal`; 13 ticks in all.
- **Decoded:** `Rampage sent 2 [{Kind:"spawnAoE_hook" ... Tag:"seeker_missile_cluster"} {Kind:"arc_hook"
  ...}], port 1 [{Kind:"arc_hook" ...}]`, and `DelayedQueue.Hooks: Rampage 1 [camera_shake_hook],
  port 2 [spawnAoE_hook, camera_shake_hook]`. The hook has `preExecuteDelay 1.125` and
  `launchVfxId seeker_missile`.
- **Rampage:** `internal/abilities/systems/hook_executor_system.go:145`. `scheduleIfDelayed` does not
  queue a spawn-AoE hook that has a launch effect: it dispatches it now, and the AoE system plays
  the launch and lands the blast after the delay itself.
- **Port:** `systems_combat.go:542` queues every hook with a delay. `HookSpec` has no field for the
  launch effect.
- **Reading:** Rampage is right. In the port the missile's launch would show 1.125 seconds late, at
  the moment the blast should land, and the blast later still. The spec needs to say the hook has a
  launch effect, a flag is enough, and the executor needs the exception.
- **Gate fields:** `DelayedQueue.Hooks (count)`, `DispatchedHookSignal (count)`.

### 13. A parameter written as an expression is not evaluated

- **First tick:** 199 in `arsenal` for a damage, 242 for a DoT.
- **Decoded:** `ApplyDamageSignal[0].Damage: Rampage 43.125, port 10`, the Overload payoff, authored
  `"$ctx.SourceDamage * 2.5"` with a source damage of 17.25. `DoT#94.DamagePerTick: Rampage 3, port
  1`, the Flame Spitter's burn, authored `"$ctx.SourceDamage * 0.3"`. At 270 the port's default
  happens to be the larger: `Rampage 9.375, port 10`.
- **Rampage:** `internal/abilities/systems/hook_utils.go:264` resolves a parameter that is a string
  over the hook's context when the handler reads it (`resolveContextFloatExpr`,
  `hook_context_resolver.go:207`); `$ctx.SourceDamage` is `ExtraData.SourceDamage`
  (`hook_context_resolver.go:163`).
- **Port:** `HookSpec.Damage` is a float32 (`types.go:383`) and `HookContext` (`types.go:583`) has
  no source damage. The bridge can only give 0 for an expression, and the handlers then take their
  defaults: 10 for a damage (`math.go:414`), 1 a tick for a DoT (`systems_dot.go:142`).
- **Reading:** known to the port's own tests (`shipped_milestones_test.go:310`,
  `kill_crit_instance_test.go:67`), and now measured. Most hooks that author their damage this way
  ride a projectile's damage budget and never read the parameter, which is why only 10 ticks differ
  in a damage and 6 in a DoT; the stack payoffs and the burn do read it. The spec needs the factor and the
  context the source damage.
- **Gate fields:** `ApplyDamageSignal.Damage` and what follows a damage (as in 8, and
  `DamageAppliedSignal.TargetHPBefore`); `DoT.DamagePerTick`.

### 14. A DoT with a tag is named by the tag alone in Rampage, by tag and entity in the port

- **First tick:** 242 in `arsenal` when the burn is applied, 322 when it is removed.
- **Decoded:** `StatusEffectApplied[0].EffectID: Rampage "flame_spitter_dot_tag", port
  "flame_spitter_dot_tag_94"` (the port's entity number read as Rampage's).
- **Rampage:** `system/dot_status_effect.go:19`: `DoTEffectID` returns the tag when there is one.
- **Port:** `math.go:344`: the tag, an underscore and the DoT's entity.
- **Reading:** the port's is the better ID, since two DoTs under one tag on two mobs share
  Rampage's, and it is not Rampage's. A client pairs applied with removed by it and the port's two
  events agree with each other, so nothing breaks unless a client reads the ID.
- **Gate fields:** `StatusEffectApplied.EffectID`, `StatusEffectRemoved.EffectID`.

### 15. The blast of an exploding mob is queued as an on-hit hook; Rampage's has no trigger

- **First tick:** 390 in `arsenal`, again at 458.
- **Decoded:** `DelayedQueue.Hooks[0].Context.Trigger: Rampage "", port "on_hit"`, for each of the
  blast ability's two cast hooks.
- **Rampage:** `internal/enemies/systems/enemy_explosion.go:181`: `buildDetonationHookContext` sets
  the place and the ability and no trigger type.
- **Port:** `systems_combat.go:1053`, `Trigger: TriggerOnHit`.
- **Reading:** the port is wrong for parity, and it can change what fires: the executor's
  `onlyTriggerType` gate compares the trigger, so a blast hook gated to `on_hit` passes in the port
  and is dropped in Rampage. Neither of the shipped blast's hooks has the gate.
- **Gate fields:** `DelayedQueue.Hooks.Context.Trigger`.

### 16. A killing blow lights the fuse but does not start the fuse ability

- **First tick:** 350 in `arsenal`, again at 418.
- **Decoded:** `AbilityRuntime#72.Phase: Rampage 1, port 2`: targeting in Rampage, awaiting a
  command in the port. The row is the mob's `exploding_mob_fuse` ability.
- **Rampage:** `internal/enemies/systems/enemy_death_fuse.go:64`. The damage system's hook for a
  lethal hit (`main.go:611`) starts the mob's fuse ability, as the mob's own trigger would
  (`triggerMobAbilityByOwner`, `mob_ability.go:428`), then stamps the cast lock.
- **Port:** `systems_damage.go:285`, `tryLightFuse`, stamps the lock (`:304`) and nothing else. The
  damage system has no handle on `AbilityRuntime`.
- **Reading:** Rampage is right: its comment says the cast is what gives the client the countdown
  and the telegraph. The port's mob holds still and goes off unannounced, though at the same tick:
  the lock, the detonation at 390 and 458 and the mob's death all match. Tick 350 is also a tick
  with a critical strike that rolled differently on this very mob, and the divergence is not the
  roll's: both hits are lethal, a mob's abilities are judged while it lives, and tick 418 shows the
  same with no roll.
- **Gate fields:** `AbilityRuntime.Phase`.

### Choices the bridge makes that are yours to overrule

Each of these decides what the gate lists, and none is the only reading.

- **An expression is given to the port as 0** (13). The port's own shipped-data tests leave such a
  parameter out, which is the same thing.
- **`ApplyDamageSignal.ManualAttack` is given as Rampage's answer to `IsManualPlayer(caster)`** (8),
  on the damages the oracle feeds and on the ones it expects. Read as "always false in Rampage", the
  flag would not be listed, and the doubled damage would be the only sign.
- **A consume-stacks hook is one kind in the port and a marked apply-stacks hook in Rampage**, and
  the bridge maps one to the other (BOUNDARY.md, Hooks). It is not listed as a divergence.
- **A hook's float64 place is a divergence** (10), **a client event's is a forced difference.**
- **A reference to a dead entity** is the entity's own value in the port and `MaxUint32` in Rampage
  once a stale-reference system has run. The oracle reads them as equal (BOUNDARY.md, forced
  difference 1), so the port matches without the two systems.

### What Rampage's melee sends that the port has no place for

`melee_contact_resolved`, a system event from the melee system to the systems that move the player
and spend the swing, once for each contact. The port has no signal for it. It is skipped as an
output, as `player_downed_system` is.

### Gate fields of the second pass

| Divergence | Run | Fields in the gate files |
|---|---|---|
| 8 | `dungeon` | `signal ApplyDamageSignal.ManualAttack`; `signal DamageAppliedSignal.Amount`, `.EffectiveAmount`, `.OverkillAmount`; `event DamageApplied.Damage`; `event EnemyHealthUpdate.HP`, `.Damage`; `state Health.HP`; `state Metric.DamageDealt`, `.MobsDefeated`; `state DelayedQueue.Deaths (count)`; `signal EnemyDeathSignal (count)`; `entity EnemyTag (only in the port)` |
| 9 | `dungeon` | `signal ExecuteHookSignal.Context.SourceKind`, `signal DispatchedHookSignal.Context.SourceKind`, `signal ApplyDamageSignal.SourceKind` |
| 10 | both | `...Context.TargetPos.X`, `.Y` on `signal ExecuteHookSignal`, `signal DispatchedHookSignal` and `state DelayedQueue.Hooks` |
| 11 | `dungeon` | `physics OverlapAABB (asked only by the port)`, `(asked only by Rampage)`; `physics CircleSweep (asked only by Rampage)`; `physics WallBlocksLOS (asked only by the port)`; `state MeleeHistory.Targets (count)`; the `(count)` lines of the six streams; `entity EnemyTag (only in Rampage)` |
| 12 | `arsenal` | `state DelayedQueue.Hooks (count)`, `signal DispatchedHookSignal (count)` |
| 13 | `arsenal` | `signal ApplyDamageSignal.Damage`; `state DoT.DamagePerTick`; and the damage fields of 8, with `signal DamageAppliedSignal.TargetHPBefore` |
| 14 | `arsenal` | `event StatusEffectApplied.EffectID`, `event StatusEffectRemoved.EffectID` |
| 15 | `arsenal` | `state DelayedQueue.Hooks.Context.Trigger` |
| 16 | `arsenal` | `state AbilityRuntime.Phase` |
| 7 | `arsenal` | `forced: critical strike roll`, 14 ticks |

## Still open

Divergences 8 to 12 and 14 to 16 were then fixed in the port, to match Rampage, and one more that
fix 11 brought out (17, below). The text of the second pass above is the port before the fixes. The
port's registered types changed, so the schema hash is now `a49077c8fac6`, and because a field was
removed and one retyped the lock's protocol epoch is 2.

| Divergence | What the port does now | Where |
|---|---|---|
| 8 | `GamePhase.ManualCombat` says the match is a Combat Dungeon. There the damage system doubles what a player deals to an enemy, a boss or a construct, before wildcards and the critical strike. `ApplyDamageSignal.ManualAttack` and the factor of 1.25 are gone. | `stubs.go`, `systems_damage.go` (`dealtByManualPlayer`) |
| 9 | `SourceKind` has Rampage's six kinds and no melee kind. A melee hit carries its move's kind, which `MeleeContactSignal.SourceKind` brings. The wildcard bucket that was `MeleeDamageMultiplier` is `ArcDamageMultiplier`, picked by an arc. | `types.go`, `stubs.go`, `systems_melee.go` |
| 10 | `HookContext.TargetPos` is a `TargetPoint` of three float32. A melee hit narrows the enemy's place on the ground and sets no altitude; a kill, a critical strike and a death blast narrow all three coordinates. | `types.go`, `systems_melee.go`, `systems_damage.go`, `systems_combat.go` |
| 11 | `MeleeContactSignal` carries the direction, the pattern, the arc, the radius and the two ends of the interval, and `MeleeHistory` the thrust's tip. The melee system asks physics for Rampage's box and tests Rampage's shape, a sector or the path of a tip, then asks for a wall. It runs in a Combat Dungeon only, and resolves nothing for a swing bound to no ability. | `systems_melee.go` |
| 12 | `HookSpec.LaunchVFXID`. The executor does not delay a spawn-AoE hook that has one. | `types.go`, `systems_combat.go` (`delayedByExecutor`) |
| 14 | A tagged DoT's effect ID is the tag alone. | `math.go` (`DoTEffectID`) |
| 15 | The death blast's hooks carry no trigger. | `systems_combat.go` (`MobDeathExplosionSystem`) |
| 16 | A killing blow that lights a fuse starts the mob's fuse ability, then stamps the lock. The lock is the tick plus the mob's fuse length, with no fallback of one second for a length of zero, which Rampage does not have either (`enemy_death_fuse.go:71`). | `systems_damage.go` (`tryLightFuse`, `startMobAbility`) |

The sine, cosine and hypotenuse of the arc test are `detmath`'s, which on plain amd64, where the
traces were recorded, return the bits of `math.Sincos` and `math.Hypot` and return the same bits on
the other targets. Every product is rounded before it meets a sum, as Rampage's are on that target.

### 17. An apply-damage hook names the ability its damage counts for

- **First tick:** 155 in `dungeon`, once fix 11 let the spear's thrust land.
- **Decoded:** `ApplyDamageSignal[0].SourceAbilityID: Rampage "manual_spear", port
  "manual_spear_jab"`.
- **Rampage:** `internal/abilities/systems/apply_damage_hook_system.go:90`. The damage's source
  ability is the hook's `sourceAbilityId` parameter, and the hook's own ability without one. Each
  move of a manual weapon is an ability of its own and names the weapon.
- **Port:** took the hook's own ability always; `HookSpec` had no field for the parameter.
- **Fixed with the rest:** `HookSpec.SourceAbilityID`, read by `damageSourceAbility` in
  `systems_damage.go`. The sword's one move is the weapon's own ability, which is why the first pass
  over `dungeon` did not show it.

### The numbers after the fixes

| Run | Ticks | Port left to itself | Port resynced after every tick |
|---|---|---|---|
| `coop` | 1199 | 549 match exactly, first divergence at tick 530 | 1195 match exactly (as before), 1 diverges, 3 judged in part |
| `combat-commands` | 699 | 696 match exactly, first divergence at tick 150 | 696 match exactly (as before), 3 diverge |
| `dungeon` | 319 | 319 match exactly, no divergence (was 107) | 319 match exactly, no divergence (was 252) |
| `arsenal` | 479 | 158 match exactly, first divergence at tick 139 (was 151, at 39) | 452 match exactly (was 431), 13 diverge, 14 judged in part, 1 of which diverges in what was judged (451, for 13; 350 no longer does) |

### What the gate files still list

| Gate line | Run and ticks | Divergence | Why it is still there |
|---|---|---|---|
| `signal ApplyDamageSignal.Damage` | `arsenal` 199, 244 to 247, 270, 401, 404, 405, 451 | 13 | Open, and outside this port: the parameter is authored as an expression over the hook's context (`"$ctx.SourceDamage * 2.5"`), which Rampage evaluates in `hook_context_resolver.go`, a file the port does not have. The spec would need the expression and the context the source damage, which the emitters outside combat set. |
| `state DoT.DamagePerTick` | `arsenal` 242 to 245, 402, 403 | 13 | The same, for the burn authored `"$ctx.SourceDamage * 0.3"`. |
| `signal DamageAppliedSignal.Amount`, `.EffectiveAmount`, `.TargetHPBefore`; `event DamageApplied.Damage`; `event EnemyHealthUpdate.HP`, `.Damage`; `state Health.HP`; `state Metric.DamageDealt` | `arsenal` 199, 244 to 247, 401, 404, 405 | 13 | What follows from a damage of another size in the same tick. |
| `forced: critical strike roll` | `arsenal`, 14 ticks; `coop` 530, 799, 1080 | 7 | Kept on purpose, as above: the roll is seeded with entity IDs. |
| `entity AbilityInstance (only in Rampage)` | `coop` 600 | 6 | Kept on purpose, as above. |
| `event StatusEffectApplied (count)` | `combat-commands` 150, 170, 260 | 5 | Kept on purpose, as above. |

`dungeon` lists nothing.

### What of Rampage's melee the port still leaves out

None of these shows in the four runs, and each belongs to a file of Rampage the port does not have.

- **The swing's cast hooks.** When a swing is first bound to its ability Rampage runs the ability's
  pre-cast and cast hooks once (`BindManualStrike`, `internal/abilities/systems/manual_melee.go:24`).
  The port's signal carries the bound ability's kit and the melee system raises its `OnMeleeHit`
  hooks only. The sword's and the spear's moves in `dungeon` have no cast hook.
- **Combat mana.** `gainCombatMana_hook` (`manual_melee.go:68`) is one of the three hooks Rampage's
  executor handles itself; the port drops it.
- **Hits carried over from an older save.** A contact with sequence 0 starts its history from the
  contact's `LegacyHits`, and a history kept on the actor entity is moved to its own
  (`system.go:96` and `:113`). The port's signal has no `LegacyHits`.
- **`melee_contact_resolved`**, as said above.

One more does not show because the oracle has no field to compare, not because the runs miss it:

- **The direction of a hit.** Rampage's hook context carries an impact direction
  (`ImpactDirectionX` and `ImpactDirectionZ`, `internal/abilities/events/hook_types.go:140`). A
  melee hit sets it to the swing's direction (`manual_melee.go:98`), a projectile's, an orb's and an
  AoE's hit to their own, and the knockback handler, which is outside combat, pushes along it
  unless the hook asks for a sideways push, and falls back to another direction only when there is
  none (`apply_knockback_hook_system.go:271`). The port's `HookContext` has no such
  field, so every hook leaves the port's executor without one: in `dungeon` the 22 knockback hooks
  of the sword's hits, which carry the direction in Rampage and which the port's melee system now
  raises itself. The bridge drops the field on both sides (BOUNDARY.md, Hooks), so no gate can list
  it. The context needs the two float32, and the melee system has the direction on its signal.
