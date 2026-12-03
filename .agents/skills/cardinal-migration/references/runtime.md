# Runtime, toolchain and operations

## Versions

- world-engine `v0.18.0`. It has the same Cardinal API, snapshot format and generated
  code as v0.17.x, adds `cardinaltest.NewTestWorld`, and removes the pprof server and the
  debug `StreamPerf` RPC. v1.0.0 and v1.0.1 are retracted; v1.0.1 is v0.17.1. From a
  v1.0.1 pin, `go get ...@v0.18.0` downgrades by semver and works; `@latest` resolves to
  v0.18.0.
- Go `1.27.1`. The API uses generic methods (`w.RegisterComponent[T]()`, `w.Component[T]()`). Set `go 1.27.1` in
  go.mod; `go get` raises it for you. Builders pinned to an older Go image fail.
- World CLI ships in the world-engine module. Install the global command with
  `go install github.com/argus-labs/world-engine/cli/cmd/world@latest`. After `go get`,
  pin it in the project:

  ```sh
  go mod edit -tool=github.com/argus-labs/world-engine/cli/cmd/world
  go mod tidy
  ```

  Inside the project, `world` then runs the version go.mod pins. `world --version` there
  prints `v0.18.0`. Add the tool only after `go get`: the path does not exist in v0.16.x.
  The tool adds World CLI's dependencies to go.mod (a template game went from 91 to 254
  lines). The shard image still builds only the shard.
- The `install.world.dev` scripts and `world update` install world-cli 2.5.1, the last
  standalone release. It generates the same code as v0.18.0, but its `world mcp`
  `get_state` cannot read v0.17 or later state (Tooling that reads world state). Those
  scripts are deleted; install with `go install` only.

## From v0.17.x to v0.18.0

| Change                                                                           | Action                                                                     |
| -------------------------------------------------------------------------------- | -------------------------------------------------------------------------- |
| `WorldOptions.Pprof` removed                                                     | Delete the field: `unknown field Pprof in struct literal`                  |
| `CARDINAL_PPROF` and the :6060 pprof server removed                              | Delete from deploy config; the variable is silently ignored (Telemetry)    |
| Debug `StreamPerf` and its messages removed from the Go, TS and C# protos        | Drop callers; a v0.18 shard answers `Unimplemented`. Use OTel spans        |
| Operator `Profile` and `StreamShardPerf` RPCs removed                            | Drop callers of `cli/proto/.../operator/v1`                                |
| `testutils.RandMapKey` needs `cmp.Ordered` keys                                  | Sort or convert other key types                                            |
| `cardinaltest.NewTestWorld`, `cardinaltest.RequireDeterministic` added                   | Port system tests (bootstrap.md, Testing one system)                       |
| DST: a logged `TEST_SEED` replays the run                                        | v0.17.x seeds do not; rerun DST on v0.18.0 for replayable seeds            |
| `RunE2E` sends `X-Email`, so DEV auth accepts its commands                       | None. In v0.17.x it failed with `Unauthenticated` on the first command     |
| `SendCommandWithReply` registers its waiter before enqueueing                    | None. Fewer spurious reply timeouts                                        |
| Debug reset clears pending system events                                         | None                                                                       |

Snapshots, generated wire code, `.proto` output, client SDKs, `world.toml`, the other
`CARDINAL_*` variables and every World CLI command and flag are unchanged.

## After v0.18.0 (unreleased): player auth

| Change                                                                                     | Action                                                                                                    |
| ------------------------------------------------------------------------------------------ | --------------------------------------------------------------------------------------------------------- |
| `cardinal.User` and `UserFromContext` removed; `PlayerFromContext` returns `*Player{ID}`   | Rename callers. The name, email and JWT claim fields are gone                                             |
| DEV auth reads `X-Player-Id` instead of `X-Email`; `RunE2E` and World CLI MCP send it      | Send `X-Player-Id` from dev tools. `X-Email` alone gets `Unauthenticated`                                 |
| ARGUS auth accepts only EdDSA game tokens with `aud` = `<org>/<project>`, `exp` and `sub`  | Upgrade clients to Unity SDK 0.5 together. Older login tokens get `Unauthenticated`                       |
| `CommandContext.Persona` replaced by `Player()`, `Shard()`, and `Sender()` methods | Use `cmd.Player()` for player checks and `SendTo`; `cmd.Shard()` for shard senders; `cmd.Sender()` for logs |
| Under ARGUS, the player ID is the token's `sub`, not the account `id` claim                | State keyed by old persona IDs does not carry over                                                        |
| `iscv1.Persona` removed; shards send `InterShardCommand{command, sender}` over NATS        | Stop setting `Persona` on client commands. Upgrade every shard of a game together                         |
| Tick link attribute `cardinal.command.persona` renamed `cardinal.command.sender`           | Update trace queries                                                                                      |
| `SendCommandWithReply` resolves only on `SendTo` the requesting player or `Broadcast`      | Reply with `w.SendTo` to the ID from `cmd.Player()`. A `SendTo` to another ID now times out the request   |
| ARGUS startup fails when `CARDINAL_ORG` or `CARDINAL_PROJECT` contains `/`                 | Rename the organization or project                                                                        |
| `cardinal.NewArgusAuthenticator` exported                                                  | Services outside Cardinal pass its `Authenticate` to `authn.NewMiddleware` instead of their own JWT check |

## After v0.20.0 (unreleased): service addresses

A Cardinal address is `<project>.<shard_id>`; the region and organization are gone. These rows
replace the `aud`, `CARDINAL_ORG` and `InterShardCommand` rows above.

| Change                                                                                                                             | Action                                                                                                                          |
| ---------------------------------------------------------------------------------------------------------------------------------- | ------------------------------------------------------------------------------------------------------------------------------- |
| `WorldOptions.Region` and `WorldOptions.Organization` removed                                                                      | Delete both fields: `unknown field Region in struct literal`                                                                    |
| `cardinal.OtherWorld` and lobby `ShardAddress` are `{Project, ShardID}`                                                            | Delete `Region:` and `Organization:` from every literal                                                                         |
| `CARDINAL_REGION` and `CARDINAL_ORG` removed                                                                                       | Delete from deploy config; the variables are silently ignored                                                                   |
| Shard IDs must be unique within a project, across regions                                                                          | Put the region in the shard ID (`gameplay-usw1-3`) when a game runs in several regions                                          |
| Project and shard ID are validated at startup; the project allows only `[a-z0-9-]` | Rename a project that has `_` or uppercase letters: `invalid project or shard ID` |
| ISC sends the raw command protobuf on `<to>.isc.<name>.<from>`, such as `rampage.gameplay-usw1-3.isc.plat_result.rampage.platform` | Upgrade every shard and service of a game together. NATS publish permission template: `*.*.isc.*.{{name()}}`                    |
| `cmd.Shard()` returns `<project>.<shard_id>`                                                                                       | Superseded: `cmd.Shard()` now returns `cardinal.OtherWorld` (see typed handles below) |
| ARGUS requires `CARDINAL_ARGUS_AUTH_GAME_ID` (`ArgusAuthGameID`); token `aud` must equal it                                        | Set it to the Argus Auth game ID, such as `argus/rampage`. Startup fails if it is empty or not `<owner>/<name>`                 |
| Snapshot names: JetStream bucket `<project>_<shardID>_snapshot`, S3 key `<project>/<shardID>/snapshot` | A shard finds no snapshot at the new name and starts an empty world without an error. Copy each snapshot first if its state must survive. The lobby plugin component is now `lobby_v2`, so a copied lobby snapshot fails to restore |
| World CLI MCP `send_command` drops its `region` argument                                                                           | Stop passing it                                                                                                                 |
| `world.toml` keeps `organization`; only the local cluster uses it, Cardinal does not                                               | Keep it                                                                                                                         |

## After v0.20.0 (unreleased): typed handles & paged pools

Cardinal replaced archetype tables and `cardinal.Entity` handles with paged component pools and typed
handles returned by `Register*`.

| Change                                                                                              | Action                                                                                                                            |
| --------------------------------------------------------------------------------------------------- | --------------------------------------------------------------------------------------------------------------------------------- |
| `w.RegisterComponent/Command/Event/SystemEvent[T]()` return typed handles; `w.Component/Command/Event/SystemEvent[T]()` look them up | Capture handles during setup and store them on systems or close over them in `w.AddSystem`                                        |
| `cardinal.Entity`, `cardinal.Search`, `w.Contains[A]()`, `w.Exact[A]()`, `w.Entity(id)`, `w.Create[A]()` removed | Use `w.Create() EntityID`, `w.Destroy(id)`, `w.Alive(id)`, `Component[T]` handles, and `cardinal.Query` / `Query2`–`Query4`      |
| `w.Commands[T]()`, `w.Broadcast`, `w.SendTo`, `w.EmitSystemEvent`, `w.SystemEvents[T]()` removed    | Use `Command[T].All()`, `Event[T].Broadcast`/`SendTo`, `SystemEvent[T].Emit`/`All()`                                              |
| `cardinal.BaseCommand`, `cardinal.BaseEvent`, and required `Name()` removed                         | Plain Go structs work; implement `cardinal.Named` (`Name() string`) to pin wire/snapshot names (required for generic types)       |
| `Component[T].Get` / `MustGet` / `Set` / `Query*` return direct `*T` pointers                       | Mutate fields in place (no `Set` needed); never retain `*T` past `Remove`/`Destroy`/restore (quarantined outside `-tags release`) |
| Plain Go `[]T`, `map[K]V`, and non-cyclic `*T` allowed in components                                | Exclusive ownership required (alias detector runs in `TestWorld`/DST); sort keys when iterating plain maps; cyclic mutable types rejected |
| `TestWorld.Command` renamed to `TestWorld.SendCommand`; `TestWorld.RunFunc` added                   | Rename `w.Command(...)` -> `w.SendCommand(...)` in tests                                                                          |
| `cardinal.WithName(name)` added; `Event.SendTo("")` panics unconditionally                          | Use `WithName` to set custom trace span names; use `Broadcast` instead of empty recipient                                         |
| Player IDs are `cardinal.PlayerID`: `Player.ID`, `cmd.Player()`, `cmd.PlayerID()`, `Event.SendTo`, `TestWorld.SendCommand`, `Sent.Recipient` | `cardinal.PlayerID` is an alias of `string`: no conversions; use the name to document which strings are player IDs. Wire, snapshots and schemas are unchanged |
| `cmd.Shard()` returns `cardinal.OtherWorld`, replacing the `<project>.<shard_id>` string             | Compare against an `OtherWorld`. `cmd.Sender()` still returns the string for logs                                                 |
| `cmd.Reply(evt, v)` added; `SendCommandWithReply.event_name` optional                            | Replace `evt.SendTo(cmd.PlayerID(), v)` with `cmd.Reply(evt, v)` in systems before clients drop `event_name`: an unnamed request fails with `FAILED_PRECONDITION` when its tick sends no `Reply` |
| `physics2d`: `Shapes`, `ChainPoints`, `ActiveContacts.Pairs` are plain Go slices                    | Replace `immutable.Slice` helpers with plain Go slices; do not share backing slices across entities                               |

## Generated wire code

Every component, command, event and system event must implement `SizeWire() int` and
`AppendWire([]byte) []byte`. Generated code from world-cli before 2.4.9 does not, and fails
with `X does not satisfy ... (missing method AppendWire)`.

World CLI (2.5 and later) discovers wire types only from `w.RegisterCommand/RegisterEvent/
RegisterComponent/RegisterSystemEvent[T]()` calls, and from `w.SendToShard(to, Cmd{...})`
for command types inside the directory being generated. It no longer understands the
v0.16 fields (`WithCommand[T]`, `Ref[T]`, ...). So:

1. Generate after systems, entities and plugins are converted (workflow step 7). Discovery
   hides `wire.gen.go` and tolerates the missing wire methods, but every other package must
   type-check. Before that it stops with `DISCOVERY FAILED — the backend has type errors
   outside the generated wire layer`. (On untouched code, before `go get`, it runs: use
   that to size the work.)
2. Delete the stale `wire.gen.go` files the audit lists first. Once a field changes shape
   they break the build (`cannot range over c.Rows (variable of struct type
   immutable.Slice[...])`), and generation replaces them anyway.
3. Run the command the project used before (README, Makefile, CI). If nothing records it,
   match the existing `gen/` location: `world sdk generate shards/<id> --go-out
   shards/<id>/gen`. When shards share one `--go-out` (for example `./gen`), generate from
   the repo root in one run. A per-shard run into a shared directory deletes the other
   shards' output. Repo-wide generation is all-or-nothing: one violation in any shard
   blocks every shard.
4. Register the declared type, not an alias (`type Config = other.Config`). World CLI
   reports a registered alias as `undeclared`.
5. `world sdk generate --no-emit` prints discovery findings and exits non-zero if anything
   blocks.
   - `undeclared`: a type reaches a cardinal generic (`w.Component[T]()`, `w.Command[T]()`)
     without a Register* call. Add the registration.
   - `ORPHANS` (exit 0, but treat as a failure): a type has a `Name()` but no Register*
     call. A real generate skips it. A missing `RegisterEvent` shows up only here, not
     as `undeclared`. If the game uses the type, add the registration. Expected orphans:
     types v0.16 never registered either (an unused template command, unused tags), and look-alike
     packages' types.
6. `gen/**/*.pb.go` and client SDK output should not change. If they do, the proto schema
   changed; ship the new client SDK with the shard. Games scaffolded from a world-cli
   template may see generated files move and proto package names change on the first
   regenerate. The wire bytes are the same, but client SDKs still need regenerating.

World CLI refuses `[]T`, `map`, pointer and interface fields in wire types, server-only
components included. Recipes are in older-versions.md (From v0.16.4).

## Snapshots

The snapshot format changed in v0.16.9 without a version bump. Tested in a local cluster
with v0.16.7 and v0.16.9 games:

| Snapshot written by          | Read by v0.17 or v0.18     | New snapshot read by the old build |
| ---------------------------- | -------------------------- | ---------------------------------- |
| v0.16.8 or earlier           | fails, shard restart-loops | wrong world, no error              |
| v0.16.9, v0.17.x or v1.0.1   | restores                   | restores                           |

Details for v0.16.8 or earlier:

- New build, old snapshot: `failed to restore state from snapshot: refusing to restore
  snapshot: failed to unmarshal snapshot: proto: cannot parse invalid wire-format data`,
  logged as `failed running world`. `StartGame` returns and the process exits with code 0,
  so Kubernetes shows `Completed` and restarts it forever. It does not overwrite the
  snapshot, so every restart fails the same way. Look for this line in the shard logs,
  not for a crash.
- Old build, new snapshot: restores with no error and a wrong world. It keeps the tick
  height and loses the entities (a v0.16.7 build came up with 0 of 11), or shows phantom
  ones.

What to tell the user:

- From v0.16.8 or earlier, delete each shard's snapshot at deploy. JetStream: object
  `snapshot` in bucket `<org>_<project>_<shardID>_snapshot`. S3: key
  `<org>/<project>/<shardID>/snapshot` in `CARDINAL_S3_BUCKET`. Or point the shard at a
  fresh location.
- Local: `world purge` deletes the whole local k3d cluster, snapshots included. Then
  `world start` again.
- Rolling back to v0.16.8 or earlier requires deleting the new snapshots first.
- A shard with no `SnapshotStorageType` in `main.go` and no
  `CARDINAL_SNAPSHOT_STORAGE_TYPE` defaults to NOP and never persisted state, so there is
  nothing to wipe. The multi-shard template is one. Check before telling the user.
- A snapshot that holds a component the build no longer registers also fails to restore:
  `snapshot entity N holds component "x", which this build does not register`.
- **If the game compares snapshot or payload bytes or hashes across the upgrade** (golden
  files, dedup, change detection): tell the user unchanged state can encode to different
  bytes. Map entries sort by key value, sized integer map keys (`int8`, `uint32`, ...) use
  their shortest encoding, and nil and empty slices or maps encode differently. Both builds
  decode either form.

Do not delete remote snapshots yourself.

## Telemetry

Every tick is now a root span with one child span per system, sampled at
`OTEL_TRACE_SAMPLE_RATE` (default 1.0, always sample). Set it explicitly in production.

| Env var                                              | Change                                                                                                                             |
| ---------------------------------------------------- | ---------------------------------------------------------------------------------------------------------------------------------- |
| `OTEL_EXPORTER_OTLP_ENDPOINT`                        | Default is now `groundcover-sensor.groundcover.svc.cluster.local:4317` when unset. Empty disables tracing. Accepts `https://` URLs |
| `OTEL_EXPORTER_OTLP_TRACES_ENDPOINT`                 | New. Wins over the generic var                                                                                                     |
| `OTEL_EXPORTER_OTLP_INSECURE`, `..._TRACES_INSECURE` | New. Apply to bare host:port                                                                                                       |

Under `world start`, shards log `traces export: exporter export timeout ... dial tcp
...:4317: i/o timeout` about every 15 seconds. The local operator points them at
`cardinal-operator:4317` and serves OTLP on that port, but the operator Service that World
CLI installs only exposes 8090. It is harmless, and `enable_otel` in world.toml does not
change it.

`world.toml` is unchanged. v0.18.0 removes `WorldOptions.Pprof` and `CARDINAL_PPROF`, and
nothing listens on :6060. A `Pprof:` field fails to compile; the variable is silently
ignored. Delete it from deploy config, along with any container port or scrape on 6060.
Per-system timing comes from the OTel `cardinal.system` spans. The other `CARDINAL_*`
variables are unchanged.

Code that imported `pkg/telemetry` directly: `Telemetry.Tracer` is gone since v0.17. Use
`pkg/telemetry/trace.New`. Tests that built `telemetry.Telemetry{Logger: l, Tracer: t}`
drop the field.

## Tooling that reads world state

The debug `GetState` response now carries a component name table plus entities instead of
archetypes and columns. Tools built against v0.16.8 or earlier show an empty world against a
v0.17 shard (`entity_count 0`): world-cli 2.5.1's `world mcp` `get_state`, and Cardinal
Editor builds from before v0.17. The project-pinned World CLI reads it: run `world mcp`
inside the project and call `get_state` with the shard ID. It returns every entity with
decoded components.

Game tools that read GetState walk the name table:

```go
ws := resp.GetSnapshot().GetWorldState()
for _, e := range ws.GetEntities() {
	for i, idx := range e.GetComponents() {
		name := ws.GetComponents()[idx] // component Name()
		payload := e.GetPayloads()[i]   // AppendWire bytes; decode with T{}.UnmarshalWire
		_, _ = name, payload
	}
}
```
