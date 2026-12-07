# Rampage on the new Cardinal

Rampage's combat, ported to `pkg/cardinal`, and run the way a game ships: one process that
serves a shard to its players and keeps a journal on disk.

| Directory | What it is |
|---|---|
| `combat/` | The port of Rampage's combat systems (28 systems, 56 registered types), with its own `cardinal.lock` and generated codecs. |
| `combat/parity/` | The oracle: the port replayed against traces recorded from Rampage's own combat, tick by tick. |
| `arena/` | A small game around combat: heroes that the players steer, mobs that spawn at the rim and walk at them, a grid that answers combat's physics queries from the positions in the tables, runs that end and start again. Everything in it comes from player commands and from state, so a replay of the journal reproduces every digest. |
| `shard/` | The binary: `host.Wire`, `host.Configure`, `host.Main` over `transport.Module()`, the arena, combat. `shard/game` holds its modules, its configuration and the lock of the whole shard. |
| `fullstack/` | Tests that build the binary and play it over the real transport, and the Tier S benchmark. |

## Run the shard

A shard listens on port 5000 of every interface unless `CARDINAL_LISTEN` says otherwise. On a
machine you share, always give it an address; `127.0.0.1:0` lets the system pick a port, and the
line `the shard is serving` in the log names it.

```sh
go build -o /var/tmp/rampage-shard ./pkg/examples/rampage/shard

CARDINAL_LISTEN=127.0.0.1:0 CARDINAL_JOURNAL_DIR=/var/tmp/rampage-journal \
CARDINAL_SNAPSHOT_KEEP=-1 LOG_FORMAT=json /var/tmp/rampage-shard

# The other modes read the same environment and serve nothing.
CARDINAL_JOURNAL_DIR=/var/tmp/rampage-journal /var/tmp/rampage-shard replay --journal /var/tmp/rampage-journal --digests
/var/tmp/rampage-shard schedule
/var/tmp/rampage-shard version
```

`RAMPAGE_TIER` picks the arena: `S` is 4 heroes and 200 mobs (the default), `R` is 16 and 1,984.
`RAMPAGE_SEATS`, `RAMPAGE_MOBS`, `RAMPAGE_RUN_TICKS`, `RAMPAGE_SEED` and `RAMPAGE_CHAOS` change one
thing each (`shard/game` documents them); the `CARDINAL_` variables are the host's. A journal
belongs to the configuration it was recorded under: replay it with the same variables.
`CARDINAL_SNAPSHOT_KEEP=-1` keeps every snapshot, which a replay from tick 1 needs.

Players authenticate with the `X-Player-Id` header in the default `DEV` mode. A player that
connects gets a hero and is told which in an `arena.Welcome` event. It sends `arena.Move`,
`arena.Cast` and `arena.Swing`, and combat's own `AttackPlayerCommand` and
`InflictStatusEffectCommand`.

## Tests

```sh
go test ./pkg/examples/rampage/...             # everything below; a minute or two
go test ./pkg/examples/rampage/combat/parity/  # the oracle
go test ./pkg/examples/rampage/fullstack/ -run TestFullStack -v
```

- **The oracle** (`combat/parity`) compares the port with Rampage's combat on recorded traces.
  `combat/parity/BOUNDARY.md` says what is compared and `DIVERGENCES.md` what differs.
- **`arena`**: each rule of the arena, a 3,000-tick run that must stay a fight, the same script
  run twice to the same digests, and the grid against a brute-force search.
- **`shard/game`**: the lock is what the code gives, both packages' generated codecs bind to it,
  and a journaled run that is killed and recovered replays to the digests it had.
- **`fullstack`** starts the shard binary as a second process on a port the system picks, never
  the default one, with a file journal in a temporary directory, and kills it with the test.
  `TestFullStack`: 16 clients (`transport.Client` and `replica.Mirror`) for 2,000 ticks with
  reconnects and supersedes; the journal is then replayed in the test process, and every mirror
  must have held what its identity may see at every sampled tick and at the end, every command
  exactly one reply. `TestKillAndRestart`: the process is killed with `SIGKILL` ten times in the
  middle of such a run (`FULLSTACK_KILLS` for more), each kill aimed at one point of its work
  (records written and not synced, synced and nobody told, a snapshot half written, a tick that
  aborted), and started again on the same journal; no command may run twice, and no client may
  hold a reply to a durable command (`Cast`) of a tick the journal lost. State of lost ticks and
  the acknowledgements of other commands lost with them are counted
  (`TestAnAbortTheKillCutOff` makes, in process, the rare state a kill can leave: a last
  tick that aborted with no marker in the log to say so). `TestReplayMatrix`: one journal replayed by the binary that wrote it, a `GOAMD64=v3` build and
  an arm64 build under qemu. `TestRecordedSession`: the corpus file of one real session, which
  the C# client's `FullStackCorpusTests` decodes with the generated Rampage code (`-update`
  records it again).
- **Determinism vet**: `go run ./pkg/cardinal/vet/cmd/cardinal-vet ./pkg/examples/rampage/arena ./pkg/examples/rampage/combat`
  lists the places where a build for another architecture could compute another bit.
- **Tier S budget**: `pkg/examples/rampage/fullstack/tier_s.sh` measures the tick boundary
  at 20 Hz, per phase, and prints the load average beside every number.

After a change to a package's types run `go run ./cli/cmd/world gen <package>` on it, then
`go test ./pkg/examples/rampage/shard/game -run TestLockIsCurrent -update` for the shard's
lock. The arena's type IDs start at 1000 so that they never meet combat's; `shard/game` says why.

## What is covered, and what is not

Covered: the 28 combat systems, on the whole stack (host, journal, transport, replication, a Go
mirror and the C# client's decoder), with a game around them that is deterministic.

Not covered, and left for M12b: the rest of Rampage (ability casting and targeting, projectiles,
mob AI, pickups, rooms, progression: 65 of its 100 gameplay files), which the arena stands in for
with far simpler rules; Rampage's real physics, which the arena's grid replaces; a Unity client
playing the shard, as opposed to the C# runtime decoding its recorded frames; interest
management (every client here sees the whole arena); and more than one shard.
