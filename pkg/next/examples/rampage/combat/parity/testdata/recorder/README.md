# The recorder

The traces in the directory above were recorded from Rampage (`rampage-backend` at `5a9f8988`) by
two test files that live here as `.go.txt`, so that this repository does not try to build them:

- `combattrace_test.go.txt` is the recorder, `TestCombatTrace`.
- `combattrace_discover_test.go.txt` is a survey tool, `TestCombatDiscover`. It was used to find
  which systems write which components, and is not needed to record.

Both go into `shards/gameplay/` of a Rampage checkout, without the `.txt`. They are test files of
package `main` and change no file of Rampage. The recorder wraps every system of the world it is
given, so it can say which system changed what; `BOUNDARY.md` two directories up says what a trace
holds.

## Recording

From the root of the Rampage checkout:

```sh
cp <here>/combattrace_test.go.txt          shards/gameplay/combattrace_test.go
cp <here>/combattrace_discover_test.go.txt shards/gameplay/combattrace_discover_test.go

RAMPAGE_COMBATTRACE_OUT=$PWD/coop.jsonl.gz RAMPAGE_COMBATTRACE_RUN=coop \
  go test -timeout 10m -run 'TestCombatTrace$' -count=1 ./shards/gameplay/

RAMPAGE_COMBATTRACE_OUT=$PWD/combat-commands.jsonl.gz RAMPAGE_COMBATTRACE_RUN=combat-commands \
  go test -timeout 10m -run 'TestCombatTrace$' -count=1 ./shards/gameplay/
```

`coop` takes about 80 seconds and `combat-commands` about 40. No database, no Docker, no network.

| Variable | |
|---|---|
| `RAMPAGE_COMBATTRACE_OUT` | the file to write. Without it the test is skipped |
| `RAMPAGE_COMBATTRACE_RUN` | `coop` by default; any run of Rampage's `TestDifferentialTrace`, or `combat-commands` |
| `RAMPAGE_COMBATTRACE_TICKS` | the run's own length by default: 1200 for `coop`, 700 for `combat-commands` |
| `RAMPAGE_COMBATTRACE_CLOCK` | `prod` by default: the clock moves 50 ms a tick, as in production. `stock` leaves the test world's one second a tick |
| `RAMPAGE_COMBATTRACE_DIGESTS` | a directory to also write the differential trace's own per-tick digests to |

## The runs

`coop` is the scripted co-op match Rampage's differential trace plays, at its default length.

`combat-commands` is defined in the recorder (`playCombatCommands`). It plays the same match and
sends the two debug commands combat takes, which no run of the differential trace sends:
`inflict_status_effect` in each kind, on mobs and on players, and `attack_player` until a player
goes down. What Rampage's combat systems did in each run, counted as state changes, system events
and client events (`coop`, then `combat-commands`):

| Combat system | `coop` | `combat-commands` |
|---|---|---|
| `AttackPlayerSystem` | 0 | 3 |
| `InflictStatusEffectCommandSystem` | 0 | 32 |
| `ApplyStunHookSystem` | 0 | 24 |
| `StunExpirySystem` | 0 | 24 |
| `ApplyStatBoostHookSystem` | 0 | 38 |
| `BuffManagerSystem` (beyond its clock) | 0 | 35 |
| `ApplyDotHookSystem` | 12 | 30 |
| `DoTTickSystem` | 252 | 356 |
| `DamageProcessingSystem` | 187 | 122 |
| `PlayerHealthSystem` | 1066 | 683 |

Only `combat-commands` has the hooks `applyStun_hook` and `applyBuff_hook`, the client events
`status_effect_applied`, `status_effect_removed`, `speed_boost_applied`, `vfx_spawned` and
`player_downed`, and a player downed by damage. Only `coop` has a boss taking damage.

## Checks made when the traces were recorded

- **The same bytes twice.** Each run was recorded twice and the files compared with `cmp`:
  `coop.jsonl.gz` is 765892 bytes, sha256 `35f8937dfee5a8fb...`; `combat-commands.jsonl.gz` is
  408247 bytes, sha256 `117951ee014c5a24...`.
- **Recording does not change the run.** With `RAMPAGE_COMBATTRACE_CLOCK=stock` and
  `RAMPAGE_COMBATTRACE_DIGESTS`, the recorder's digests of the whole world after each of the first
  400 ticks of `coop` are byte for byte those of Rampage's own `TestDifferentialTrace`
  (`RAMPAGE_DIFFTRACE_RUN=coop RAMPAGE_DIFFTRACE_TICKS=400 RAMPAGE_DIFFTRACE_OUT=<dir>`). The
  checked-in traces use the production clock, which is a different run from the stock one by
  design: see BOUNDARY.md, forced difference 4.
- **A trace rebuilds the state it was taken from.** The recorder checks this on every tick, and
  fails if a combat system emits a system event the trace format does not list.

## Showing that the oracle can fail

`go test -overlay` lays a changed copy of one file of the port over the real one, so nothing in the
port is edited. With `systems_combat.go` copied to `/path/mutated.go` and one constant changed:

```sh
echo '{"Replace":{"'$PWD'/pkg/next/examples/rampage/combat/systems_combat.go":"/path/mutated.go"}}' > overlay.json
go test -overlay overlay.json ./pkg/next/examples/rampage/combat/parity/ -run TestParity
```

Run against the port at `278c1ab6`, each change failed `TestParity`:

| Changed | Result (`coop`, then `combat-commands`) |
|---|---|
| `mult := float32(1.0)` to `1.5` in the cooldown step (`systems_combat.go:335`) | 1257 and 758 unlisted divergences, the first `AbilityRuntime#42.CooldownRemaining: Rampage 2.7, port 2.675` at tick 27 |
| `contactDamageIntervalTicks` 10 to 11 (`systems_combat.go:13`) | 28 and 19 unlisted divergences, the first `ContactCooldowns.Hits: Rampage 0 [], port 1 [{Player:#45 Enemy:#53 Tick:169}]` at tick 179 |
| `enemyDeathEventDelayTicks` 1 to 2 (`systems_damage.go:11`) | 6 and 4 unlisted divergences, the first `DelayedQueue.Deaths[0].ExecuteAt: Rampage 87, port 88` at tick 86 |
| the critical strike roll made to succeed always (`math.go:191`, `< fraction` to `< fraction+1`) | the ticks left unjudged for a roll go from 3 and 0 to 17 and 7, which are the rolls Rampage did not win: the port's damage system rolls on every hit Rampage's does |
| `PowerForBaseDamage` 100 to 500 (`math.go:14`), which is Rampage's value | no unlisted divergence, and 28 lines of `the gate lists ... where the port no longer diverges`: a divergence that is gone fails the test too |
