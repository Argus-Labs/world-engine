# The recorder

The traces in the directory above were recorded from Rampage (`rampage-backend` at `5a9f8988`) by
three test files that live here as `.go.txt`, so that this repository does not try to build them:

- `combattrace_test.go.txt` is the recorder, `TestCombatTrace`, with the run `combat-commands`.
- `combattrace_runs_test.go.txt` holds the scripts of the runs `dungeon` and `arsenal`.
- `combattrace_discover_test.go.txt` is a survey tool, `TestCombatDiscover`. It was used to find
  which systems write which components, and is not needed to record.

All three go into `shards/gameplay/` of a Rampage checkout, without the `.txt`. They are test files
of package `main` and change no file of Rampage. The recorder wraps every system of the world it is
given, so it can say which system changed what; `BOUNDARY.md` two directories up says what a trace
holds.

## The physics plugin that reports its queries

A trace also holds what physics answered to combat. The physics plugin is a type of the
`world-engine` module Rampage depends on (v0.22.3), with no place to listen in, so the recorder is
built against a copy of that module with one file changed: `physics2d_observer.patch`, here, makes
`Raycast`, `OverlapAABB` and `CircleSweep` of `pkg/plugin/physics2d/plugin.go` report each request
and result to a variable the recorder sets. Go will not lay a file over the module cache with
`-overlay`, so the copy is given through a second `go.mod`; Rampage's own `go.mod` and `go.sum`
stay as they are.

From the root of the Rampage checkout, with `$OBS` an empty directory outside it:

```sh
src=$(go list -m -f '{{.Dir}}' github.com/argus-labs/world-engine)
cp -a "$src" "$OBS/world-engine" && chmod -R u+w "$OBS/world-engine"
patch -d "$OBS/world-engine" -p1 < <here>/physics2d_observer.patch
cp go.mod go.sum "$OBS/"
printf '\nreplace github.com/argus-labs/world-engine => %s\n' "$OBS/world-engine" >> "$OBS/go.mod"
```

Built without it, the recorder does not compile. Built with it, a run in which physics reports no
query at all fails the recorder, so a trace cannot say by accident that combat asked nothing.

## Recording

From the root of the Rampage checkout:

```sh
cp <here>/combattrace_test.go.txt          shards/gameplay/combattrace_test.go
cp <here>/combattrace_runs_test.go.txt     shards/gameplay/combattrace_runs_test.go
cp <here>/combattrace_discover_test.go.txt shards/gameplay/combattrace_discover_test.go

for run in coop combat-commands dungeon arsenal; do
  RAMPAGE_COMBATTRACE_OUT=$PWD/$run.jsonl.gz RAMPAGE_COMBATTRACE_RUN=$run \
    go test -timeout 10m -modfile "$OBS/go.mod" -run 'TestCombatTrace$' -count=1 ./shards/gameplay/
done
```

`coop` took 72 seconds and the others 33 to 41. No database, no Docker, no network.

| Variable | |
|---|---|
| `RAMPAGE_COMBATTRACE_OUT` | the file to write. Without it the test is skipped |
| `RAMPAGE_COMBATTRACE_RUN` | `coop` by default; any run of Rampage's `TestDifferentialTrace`, or `combat-commands`, `dungeon`, `arsenal` |
| `RAMPAGE_COMBATTRACE_TICKS` | the run's own length by default: 1200 for `coop`, 700 for `combat-commands`, 320 for `dungeon`, 480 for `arsenal` |
| `RAMPAGE_COMBATTRACE_CLOCK` | `prod` by default: the clock moves 50 ms a tick, as in production. `stock` leaves the test world's one second a tick |
| `RAMPAGE_COMBATTRACE_DIGESTS` | a directory to also write the differential trace's own per-tick digests to |

## The runs

`coop` is the scripted co-op match Rampage's differential trace plays, at its default length.

`combat-commands` (`playCombatCommands`) plays the same match and sends the two debug commands
combat takes, which no run of the differential trace sends: `inflict_status_effect` in each kind, on
mobs and on players, and `attack_player` until a player goes down.

`dungeon` (`playDungeon`) is a Combat Dungeon match, the one mode in which players attack by hand
and the only one in which the melee system has anything to do. Two players with sturdy accounts
walk at the nearest mob and press their attack when it is within reach: alice with the sword, an
arc, and bob with the sword and, from tick 150, the spear, a thrust. The melee system takes 96
contact intervals from its queue: 37 of the sword's two moves, `advance` and `return`, and 59 of the
spear's `jab` and `lunge`.

`arsenal` (`playArsenal`) is a co-op match with debug commands on, scripted by tick:

| Tick | The script | For |
|---|---|---|
| 30 on | each player acquires weapons and upgrades, one command a tick: Flame Spitter with a critical chance of 1, Flashpoint and Pyre; Overload and an on-kill upgrade on the rifle; Windbiter with rend; Lotus of Steel with Sliced; Seeker Missile; Lightning Arc with Stormbringer. alice has the pet `shield_bot` from the start | stacks, rend, on-kill and on-crit hooks, a delayed hook, a pet shield |
| 50, 55, 240 | two `slime_balance_dummy` (400000 HP, they stand still) and two waves of three `exploding_mob` | a target that survives; fuses and blasts |
| every 60 | each player is slowed two ticks before its heal aura lands | the aura takes a status effect off |
| 150 | a hostile construct is raised between alice and a dummy. No mob or boss of the shipped data spawns one, so the recorder sends `ConstructSpawnedSystemEvent` itself, as the hook system does | a construct takes damage and dies |
| 200, 205 | `attack_player` on alice | the shield absorbs |
| 250 to 330 | the players walk away from the dummies | stacks run out; mobs catch up |
| 340 | `set_debug_player_damage_multiplier` 1000 and `spawn_boss tmp_MiniBoss_Swarm`; the players then walk to the boss, and once it is down to the exploding mobs | a boss dies to damage; a killing blow lights a fuse |
| 420, 460 | bob leaves, then alice | a player's queued hooks lose their caster |

What Rampage's combat systems did in each run: the number of ticks in which the system changed
state, sent something or asked physics a query, in Rampage's order. A write that only moves a
queue's drained tick or the buff clock is not counted.

| Combat system | `coop` | `combat-commands` | `dungeon` | `arsenal` |
|---|---|---|---|---|
| melee `ContactSystem` | 0 | 0 | 79 | 0 |
| `DelayedEventQueuePreSpawnStaleRefsSystem` | 0 | 0 | 1 | 1 |
| `EnemyCollisionSystem` | 24 | 8 | 25 | 19 |
| `AttackPlayerSystem` | 0 | 3 | 0 | 2 |
| `StunExpirySystem` | 0 | 3 | 0 | 0 |
| `StackExpirySystem` | 0 | 0 | 0 | 1 |
| `BuffManagerSystem` | 0 | 4 | 0 | 0 |
| `InvulnerabilityExpirySystem` | 1 | 1 | 0 | 1 |
| `DoTTickSystem` | 120 | 160 | 0 | 260 |
| `AbilityCooldownSystem` | 1014 | 654 | 274 | 433 |
| `InflictStatusEffectCommandSystem` | 0 | 10 | 0 | 7 |
| `DelayedEventQueueSystem` | 15 | 5 | 4 | 34 |
| `HookExecutorSystem` | 184 | 80 | 24 | 174 |
| `RendHookSystem` | 0 | 0 | 0 | 4 |
| `StackHookSystem` | 0 | 0 | 0 | 32 |
| `ApplyDamageHookSystem` | 23 | 7 | 21 | 85 |
| `ApplyStunHookSystem` | 0 | 3 | 0 | 0 |
| `RemoveStatusEffectHookSystem` | 0 | 0 | 0 | 1 |
| `ApplyStatBoostHookSystem` | 0 | 4 | 0 | 7 |
| `ApplyDotHookSystem` | 2 | 4 | 0 | 8 |
| `DotAddSystem` | 2 | 4 | 0 | 8 |
| `RemoveDotHookSystem` | 2 | 1 | 0 | 1 |
| `MobFuseDetonationSystem` | 0 | 0 | 0 | 2 |
| `DamageProcessingSystem` | 42 | 22 | 34 | 112 |
| `MobDeathExplosionSystem` | 0 | 0 | 0 | 2 |
| `CombatMetricTrackingSystem` | 36 | 16 | 34 | 100 |
| `PlayerHealthSystem` | 23 | 12 | 18 | 15 |
| `HealthUpdateEmitterSystem` | 24 | 13 | 19 | 16 |
| `DotRemovalSystem` | 2 | 3 | 0 | 6 |
| `EnemyCleanupSystem` | 7 | 4 | 3 | 10 |
| `DelayedEventQueueStaleRefsSystem` | 0 | 0 | 0 | 4 |

No row is 0 in all four. DIVERGENCES.md two directories up has the first tick of each system the
first two runs left idle and what the port did there when the runs were recorded, and under Still
open what it does now.

## Checks made when the traces were recorded

- **The same bytes twice.** Each run was recorded twice and the files compared with `cmp`:

  | Run | Bytes | sha256 |
  |---|---|---|
  | `coop.jsonl.gz` | 766896 | `b9135743a894490d...` |
  | `combat-commands.jsonl.gz` | 408784 | `a1c44eb6c13f6022...` |
  | `dungeon.jsonl.gz` | 114114 | `86d312776f2be3dc...` |
  | `arsenal.jsonl.gz` | 513527 | `0fe7c5de03063905...` |

- **Recording does not change the run, and neither does the patched plugin.** With
  `RAMPAGE_COMBATTRACE_CLOCK=stock` and `RAMPAGE_COMBATTRACE_DIGESTS`, the recorder's digests of the
  whole world after each of the first 400 ticks of `coop`, built against the patched plugin, are
  byte for byte those of Rampage's own `TestDifferentialTrace` built as Rampage builds it
  (`RAMPAGE_DIFFTRACE_RUN=coop RAMPAGE_DIFFTRACE_TICKS=400 RAMPAGE_DIFFTRACE_OUT=<dir>`, with the
  recorder's files out of the package for that build): 401 lines, sha256 `6b4cebbe7f5f14c9...`. The
  checked-in traces use the production clock, which is a different run from the stock one by design:
  see BOUNDARY.md, forced difference 4.
- **A trace rebuilds the state it was taken from.** The recorder checks this on every tick, and
  fails if a combat system emits a system event the trace format does not list.

## Showing that the oracle can fail

`go test -overlay` lays a changed copy of one file of the port over the real one, so nothing in the
port is edited. With `systems_combat.go` copied to `/path/mutated.go` and one line changed:

```sh
echo '{"Replace":{"'$PWD'/pkg/next/examples/rampage/combat/systems_combat.go":"/path/mutated.go"}}' > overlay.json
go test -overlay overlay.json ./pkg/next/examples/rampage/combat/parity/ -run TestParity
```

Run against the port at `3fa7d550` with the checked-in gates, each of these fourteen changes failed
`TestParity`. The count is of divergences the gate does not list; a run that is not named passed.

| Changed | Result |
|---|---|
| **Melee:** a swing may hit a mob it has already hit (`systems_melee.go:120`, the test of the history made never true) | `dungeon`: 369, the first `physics WallBlocksLOS (asked only by the port)` at tick 109 |
| **Melee:** an arc's reach less the body's radius, not plus (`systems_melee.go:213`) | `dungeon`: 64, the first `Metric.DamageDealt` at tick 108, where the swing lands one of its two hits (`MeleeHistory.Targets: Rampage 2, port 1`) |
| **Melee:** the history records the swinger, not the mob (`systems_melee.go:71`) | `dungeon`: 20, the first `MeleeHistory.Targets` at tick 108 |
| Stacks expire a tick late (`systems_status.go:153`) | `arsenal`: 2, the first `StackState (row only in the port)` at tick 262 |
| A rend mark lasts a tick longer (`systems_status.go:408`) | `arsenal`: 2, the first `RendMark.UntilTick` at tick 118 |
| A rend's echo is `amplifier - 0.5` (`systems_status.go:427`) | `arsenal`: 2, the first `DelayedQueue.Hooks.Context.OnHitEffectMult` at tick 139, a tick judged in part for a roll on the same mob |
| A shield's last absorb is one short (`systems_damage.go:481`, `min(dmg, RemainingAbsorb-1)`) | `arsenal`: 15, the first `PetShield.Active` at tick 392, the hit that empties the shield |
| A fuse runs a tick longer (`systems_combat.go:893`, `<` to `<=`) | `arsenal`: 17, the first `entity EnemyTag (only in the port)` at tick 390 |
| A killing blow stamps the fuse a tick later (`systems_damage.go:342`) | `arsenal`: 1, `MobAbilityState.CastLockUntilTick` at tick 418 |
| `PowerForBaseDamage` 500 back to 100 (`math.go:17`), the value lane T fixed | `coop` 153, `combat-commands` 66, `dungeon` 260, `arsenal` 473; 6 of `coop`'s on its three roll ticks |
| The critical strike roll made to succeed always (`math.go:300`, `< fraction` to `< fraction+1`) | `coop` 17, `combat-commands` 7, `arsenal` 50, the first `forced: critical strike roll` at tick 86, 86 and 40: the rolls Rampage did not win. `dungeon` rolls nothing and passes |
| `mult := float32(1.0)` to `1.5` in the cooldown step (`systems_combat.go:372`) | `coop` 1260, `combat-commands` 758, `dungeon` 153, `arsenal` 179, the first `AbilityRuntime.CooldownRemaining` at tick 27; 3 of `coop`'s on its three roll ticks, which the first version of the oracle did not judge |
| `contactDamageIntervalTicks` 10 to 11 (`systems_combat.go:12`) | `coop` 28, `combat-commands` 19, `dungeon` 69, `arsenal` 73 |
| `enemyDeathEventDelaySeconds` 0.05 to 0.1 (`systems_damage.go:12`) | `coop` 6, `combat-commands` 4, `dungeon` 3, `arsenal` 8, the first `DelayedQueue.Deaths.ExecuteAt` |

A divergence that is gone fails the test as well: the roll and the contact interval also report gate
lines `where the port no longer diverges` (9 and 4 such lines in `arsenal`).

The same fourteen changes, to the lines that then did the same, all failed against the port at
`21075b2b` too. `dungeon` then diverged on every melee hit, and the three melee changes counted 180,
36 and 14; it now matches from end to end and they count 369, 64 and 20.

Four more changes were made to the melee and Combat Dungeon code of `3fa7d550`, to find what the
runs reach. Two fail and two pass, and the two that pass are in BOUNDARY.md under Not covered:

| Changed | Result |
|---|---|
| An arc never reaches a target that only the sector's edge touches (`systems_melee.go:227`) | `dungeon` fails: 43, the first `Metric.DamageDealt` at tick 164 |
| A thrust never sweeps on from the tip its last contact left (`systems_melee.go:193`) | `dungeon` fails: 62, the first `physics OverlapAABB (asked only by the port)` at tick 156 |
| A wall never hides a target: the answer of `WallBlocksLOS` is ignored (`systems_melee.go:135`) | passes: no recorded sweep meets a wall |
| A Combat Dungeon doubles a player's damage to an ordinary enemy only, not to a boss or a construct (`systems_damage.go:316`) | passes: `dungeon` has no boss and no construct |

Seven of the fixes of `3fa7d550` were then undone, one overlaid line each, to see that the oracle
still reports what each fix removed. Every one fails, on the field and at the tick DIVERGENCES.md
gives for the divergence. Fix 10, the float width of a hook's target, is a change of type that one
line cannot undo; fix 11, the melee shape, is what the melee changes above alter.

| Fix undone | Result |
|---|---|
| 8: the Combat Dungeon factor back to 1.25 (`systems_damage.go:19`) | `dungeon`: 149, the first `Metric.DamageDealt` at tick 108 |
| 9: a melee hit carries no delivery kind (`systems_melee.go:160`) | `dungeon`: 60, the first `ExecuteHookSignal.Context.SourceKind` at tick 108 |
| 12: the executor delays a spawn-AoE hook with a launch effect (`systems_combat.go:569`) | `arsenal`: 26, the first `DelayedQueue.Hooks (count)` at tick 39 |
| 14: a tagged DoT's effect ID is the tag and the entity (`math.go:349`) | `arsenal`: 10, the first `StatusEffectApplied.EffectID` at tick 242 |
| 15: the death blast's hooks are queued as `on_hit` (`systems_combat.go:955`) | `arsenal`: 2, `DelayedQueue.Hooks.Context.Trigger` at ticks 390 and 458 |
| 16: a killing blow does not start the fuse ability (`systems_damage.go:341`) | `arsenal`: 2, `AbilityRuntime.Phase` at ticks 350 and 418 |
| 17: an apply-damage hook's `sourceAbilityId` is ignored (`systems_damage.go:82`) | `dungeon`: 17, the first `ApplyDamageSignal.SourceAbilityID` at tick 155 |
