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
the numbers above are the ones before the fixes. [Kept on purpose](#kept-on-purpose), at the end,
has the numbers after them and what the gate files still list.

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
  `MeleeDamageMultiplier` and no arc (`stubs.go`, `DamageMultiplierFor`).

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
has no pet component to find the owner by. No recorded run has a pet.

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
