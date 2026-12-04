# Hazards: changes the compiler cannot catch

Work through every item after the build is clean. For each, either fix the hits or record
why none apply. Items marked (audit) are also reported by `scripts/audit.go`.

## Registration and handles

1. (audit) Zero-value handles panic on use: a `Component[T]`, `Command[T]`, `Event[T]`,
   `SystemEvent[T]`, or `Query*` field left uninitialized compiles and panics on its first call.
   Initialize handles from `w.Register*` or `w.Component[T]()` / `w.Command[T]()` /
   `w.Event[T]()` / `w.SystemEvent[T]()` during setup.
2. (audit) Missing registration panics when `w.Component[T]()`, `w.Command[T]()`, `w.Event[T]()`,
   or `w.SystemEvent[T]()` is called, or when a client sends an unregistered command. Run the
   audit per shard directory and backstop with `cardinaltest.RunDST`.
3. Two distinct Go types with the same component, event, or system-event wire name panic at
   registration. This includes game types that reuse a plugin's names, structs that embed a
   named component, or two structs with the same bare Go name in different packages that do not
   implement `cardinal.Named`.
4. Renaming a Go struct that does not implement `cardinal.Named` changes its wire/snapshot name.
   Implement `Name() string` on client-facing commands/events and persisted components when wire
   stability across renames matters. Unnamed generic instantiations (e.g. `Box[int]`) panic at
   registration unless they implement `Name()`.
5. Two command types with the same `Name()` are not detected; the first registered wins. A
   command and an event may share a `Name()` (separate namespaces).
6. Every `Register*` panics once the world has started, including calls from `Init` systems.
7. `Event.SendTo(recipient, evt)` panics if `recipient == ""`, including in `-tags release`
   builds. Use `Event.Broadcast(evt)` to broadcast.
8. `w.SendToShard(to, cmd)` panics if `cmd` is a pointer or non-struct primitive (e.g. `42`,
   `"hello"`), unless it is a struct implementing the command payload.

## Component data, pointers, and determinism

9. **Shared mutable references diverge after snapshot restore:** components may hold plain Go
   slices (`[]T`), maps (`map[K]V`), and non-cyclic pointers (`*T`), but every component must
   exclusively own its mutable data. Never share a backing slice, map, or pointer target between
   two entities or keep an external reference to mutate later. `TestWorld` and DST run an alias
   detector on every snapshot and fail loudly if two components share mutable memory.
10. **Plain Go maps iterate in random order:** ranging over a `map[K]V` inside a system is
    non-deterministic. Sort keys (`slices.Sorted(maps.Keys(m))`) whenever iteration order can
    affect state, events, or entity creation, or use `immutable.Map[K, V]` which iterates in
    sorted key order.
11. **Stale `*T` component pointers:** `Component[T].Get`, `MustGet`, `Set`, and queries return
    direct `*T` pointers into paged component storage. Never retain a `*T` past `Remove`,
    `Destroy`, snapshot restore, or world reset. Outside `-tags release`, freed slots are
    quarantined until the end of the tick and writing through a stale `*T` panics loudly.
12. **Recursive mutable cycles:** recursive pointer, slice, or map types (e.g.
    `type Node struct{ Next *Node }`) panic at registration. Recursive trees through
    `immutable.Slice` or `immutable.Map` remain allowed.
13. **Cross-world `EntityID`:** `EntityID` values are scoped to one `World` instance. Never pass
    an ID from one world to handles of another world, and never narrow `EntityID` to `uint32`
    (which drops the 32-bit generation).

## Order and names

14. System registration order within a phase is execution order, and same-tick system-event
    delivery depends on it. Diff the new `register` against the recorded order.
15. System names in traces and logs default to `%T` for `RegisterSystem` and the function's
    runtime name for `AddSystem`. Pass `cardinal.WithName("...")` if you want a custom stable
    span name.
16. Calling `w.Component[T]()` / `w.Command[T]()` / `w.Event[T]()` / `w.SystemEvent[T]()` does
    a registry lookup — cache handles on the system struct or closure at registration time rather
    than calling them inside hot inner loops.

## Operations and tests

17. Tracing samples every tick by default. Set `OTEL_TRACE_SAMPLE_RATE` in production.
18. `CARDINAL_PPROF` is silently ignored and nothing listens on :6060. Delete it from deploy
    config along with any container port or scrape on 6060.
19. (audit) A test that reflects into `cardinal.World`'s unexported `world` or `commands` field
    still compiles until internal fields change. Port it to `cardinaltest.NewTestWorld`
    (references/bootstrap.md).
20. (audit) `go build` skips test files, and CI often runs without the repo's build tags. For
    every build constraint the audit lists, run `go vet -tags <tags> ./...` and
    `go test -tags <tags> ./...` with tags that satisfy it.
