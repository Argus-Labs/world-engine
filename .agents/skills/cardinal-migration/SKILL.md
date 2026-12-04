---
name: cardinal-migration
description: Migrate a Cardinal game to the current world-engine API (typed Component/Command/Event/SystemEvent handles, Query/Query2-Query4, EntityID, AddSystem, NewTestWorld) from v0.16.x, v0.17.x, v0.18.x, or retracted v1.0.x. Use when upgrading world-engine in a game repo, or when a build fails with errors like `undefined: cardinal.BaseSystemState`, `undefined: cardinal.Ref`, `undefined: cardinal.Entity`, `undefined: cardinal.BaseCommand`, `w.Contains undefined`, `w.Broadcast undefined`, `undefined: cardinal.NewTestWorld`, or `unknown field Pprof in struct literal of type cardinal.WorldOptions`.
---

# Cardinal migration

Port a game to the current world-engine Cardinal API. Every component, singleton, command, event,
and system event is registered on the world before `StartGame` and returns a typed handle
(`cardinal.Component[T]`, `cardinal.Singleton[T]`, `cardinal.Command[T]`, `cardinal.Event[T]`,
`cardinal.SystemEvent[T]`, `cardinal.RemoteCommand[T]`). Systems receive `w *cardinal.World` (via
`w.RegisterSystem(&S{})` — which auto-wires zero-valued exported handle and query fields — or
`w.AddSystem(func(w *cardinal.World))`), create and destroy entities by `cardinal.EntityID`
(`w.Spawn(...)` / `w.Create()`, `w.Destroy(id)`, `w.Alive(id)`), mutate components directly through
`*T` pointers, and join components with `cardinal.Query` / `Query2` / `Query3` / `Query4`.

v1.0.0 and v1.0.1 are retracted (v1.0.1 is v0.17.1 plus the retraction).

Game behavior must not change. Do not merge, split, reorder or redesign systems while
migrating. Leave game logic as it is, even where the new API invites a cleanup.

## From v0.17.x, v0.18.x, or v1.0.x

1. Update `world-engine` in `go.mod` and run `go mod tidy`.
2. Delete `Pprof:` from `WorldOptions` literals and `CARDINAL_PPROF` from deploy config if still present (references/runtime.md).
3. Delete `cardinal.BaseCommand` / `cardinal.BaseEvent` embeds if desired (they are removed; commands, events, components, and system events are plain structs, with optional `Name() string`).
4. Replace `w.Contains[A]()` / `w.Exact[A]()` / `w.Create[A]()` / `w.Entity(id)` with typed `Component[T]` handles and `cardinal.Query` / `Query2`–`Query4` (references/entities.md).
5. Replace `w.Commands[T]()`, `w.Broadcast`, `w.SendTo`, `w.EmitSystemEvent`, `w.SystemEvents[T]()` with methods on typed `Command[T]`, `Event[T]`, and `SystemEvent[T]` handles (references/systems.md).
6. Update `TestWorld` tests: `w.Command(...)` -> `w.SendCommand(...)`, `w.EmitSystemEvent(...)` -> `w.SystemEvent[T]().Emit(...)`, `e.Alive()` -> `w.Alive(id)` (references/bootstrap.md).
7. Re-run `scripts/audit.go`, check references/hazards.md, and verify (Done when).

## Before editing (from v0.16.x)

1. Run `go run <skill-dir>/scripts/audit.go <game-root>` and keep the output. It reports
   the pinned versions, a count per old pattern with example locations, stale generated
   code, and packages that look like Cardinal but do not import it.
2. Only rewrite packages that import `github.com/argus-labs/world-engine/pkg/cardinal`.
   The audit lists look-alike packages (their own `BaseSystemState`, `WithCommand`, ...).
   Leave them alone.
3. Write down the system and plugin registration order per phase from each shard's
   `main.go`. You will reproduce it exactly.
4. Tell the user whether snapshots must be wiped (Hard rules) before anything ships.
5. With more than a few dozen systems, write codemods (go/ast or go/types) for the
   mechanical steps instead of editing by hand: system conversion, plugin threading, and
   per-package test registration.

## Workflow

| Step | Do                                                                                                                    | Read                         |
| ---- | --------------------------------------------------------------------------------------------------------------------- | ---------------------------- |
| 1    | Starting from v0.16.x: check older-versions notes first                                                               | references/older-versions.md |
| 2    | Update `world-engine` and World CLI in `go.mod`, run `go mod tidy`                                                    | references/runtime.md        |
| 3    | Add one `register(w *cardinal.World)` per shard: every `Register*` call, then plugins and systems in recorded order   | references/bootstrap.md      |
| 4    | Convert each system to use typed handles (`Component[T]`, `Command[T]`, `Event[T]`, `SystemEvent[T]`)                 | references/systems.md        |
| 5    | Convert entity, component, and query code (`w.Create()`, `EntityID`, `Query`/`Query2`–`Query4`, direct `*T` mutation) | references/entities.md       |
| 6    | Rewire plugins (`physics2d`, `lobby`)                                                                                 | references/plugins.md        |
| 7    | Delete stale `wire.gen.go` files if present and regenerate with `world sdk generate` if used                          | references/runtime.md        |
| 8    | `go build ./... && go vet ./...` until clean, then `go vet -tags` per audit build constraint                          | each reference               |
| 9    | Port system tests to `cardinaltest.NewTestWorld`                                                                      | references/bootstrap.md      |
| 10   | Re-run `scripts/audit.go`, then check every item the compiler cannot catch                                            | references/hazards.md        |
| 11   | Verify (Done when)                                                                                                    |                              |

Convert one package at a time. In large games, convert helpers that take a search
alias, `*cardinal.BaseSystemState`, `cardinal.Entity`, or `cardinal.Ref[...]` before their callers.

## Hard rules

- Snapshots: snapshots written by v0.16.8 or earlier cannot be read and must be wiped at
  deploy. Check `references/runtime.md` for snapshot key and format compatibility. Never
  delete remote snapshots yourself.
- Register everything a system touches before `StartGame`. Capture the typed handles
  returned by `Register*` (or look them up once during setup with `w.Component[T]()`,
  `w.Command[T]()`, `w.Event[T]()`, `w.SystemEvent[T]()`); zero-value handles panic on use.
- Keep registration order. Systems in one phase run in registration order, and same-tick
  system events depend on it.
- Exclusive ownership of mutable fields: never share the same slice, map, or pointer
  between two components/entities. `TestWorld` and DST fail loudly on aliased references.
- Never keep a `*T` component pointer past `Remove`, `Destroy`, snapshot restore, or reset.
  Outside `-tags release`, writing through a stale `*T` panics at the end of the tick.
- Store `cardinal.EntityID` values (64-bit index + generation) in components, commands,
  maps, and system fields; never narrow to `uint32`.

## Done when

- `go build ./...` and `go vet ./...` pass, and `go vet -tags <tags> ./...` with tags that
  satisfy each build constraint the audit lists. `go build` skips test files.
- `scripts/audit.go` exits 0: no old API, no hazards, no stale generated code, and no
  command, event, system event or component used without a `Register*` call.
- Each shard passes `cardinaltest.RunDST(t, register, pre)` on several seeds.
- Existing game tests pass, including build-tagged ones (`go test -tags <tags> ./...`).
  System tests use `cardinaltest.NewTestWorld` (references/bootstrap.md).
- Your summary to the user states whether snapshots must be wiped, any hazard from
  references/hazards.md that applied, and anything left unmigrated with the reason.
