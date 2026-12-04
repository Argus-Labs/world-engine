# Bootstrap and registration

`main` declares every component, command, event, and system event up front via `w.Register*`
calls, which return typed handles (`Component[T]`, `Command[T]`, `Event[T]`, `SystemEvent[T]`).
Pass those handles into your systems (or capture them in `w.AddSystem` closures).

## Mapping

| Older API                                      | Current API                                                     | Notes                                                                      |
| ---------------------------------------------- | --------------------------------------------------------------- | -------------------------------------------------------------------------- |
| `cardinal.RegisterSystem(world, fn, opts...)`  | `w.AddSystem(fn, opts...)` or `w.RegisterSystem(&S{}, opts...)` | `fn` is `func(*cardinal.World)`; `S` implements `Run(*cardinal.World)`.    |
| `cardinal.RegisterSystemV2(world, &S{})`       | `w.RegisterSystem(&S{})`                                        | V2 is gone.                                                                |
| `cardinal.RegisterPlugin(world, p)`            | `w.RegisterPlugin(p)`                                           | Plugins register their own types.                                          |
| implicit via `Ref[C]` / `WithComponent[C]`     | `h := w.RegisterComponent[C]()`                                 | Returns `cardinal.Component[C]`. Also look up with `w.Component[C]()`.     |
| implicit via `WithCommand[T]`                  | `h := w.RegisterCommand[T]()`                                   | Returns `cardinal.Command[T]`. Also look up with `w.Command[T]()`.         |
| implicit via `WithEvent[T]`                    | `h := w.RegisterEvent[T]()`                                     | Returns `cardinal.Event[T]`. Also look up with `w.Event[T]()`.             |
| implicit via `WithSystemEvent*[T]`             | `h := w.RegisterSystemEvent[T]()`                               | Returns `cardinal.SystemEvent[T]`. Also look up with `w.SystemEvent[T]()`. |
| `cardinal.WithHook(phase)`                     | `cardinal.WithPhase(phase)`                                     | `WithHook` is kept as a deprecated alias. `WithName(s)` names a system.    |
| `WorldOptions.Pprof`, `Region`, `Organization` | removed                                                         | Delete those fields from `WorldOptions` literals.                          |

## Shape

Put all registration for a shard in one function and call it from `main`, tests, and DST:

```go
func main() {
	w, err := cardinal.NewWorld(cardinal.WorldOptions{ /* ... */ })
	if err != nil {
		panic(err.Error())
	}
	register(w)
	w.StartGame()
}

func register(w *cardinal.World) {
	// Register types first and capture handles (or construct systems via constructors taking w).
	tags := w.RegisterComponent[component.PlayerTag]()
	healths := w.RegisterComponent[component.Health]()
	attacks := w.RegisterCommand[system.AttackPlayerCommand]()
	deaths := w.RegisterEvent[event.PlayerDeath]()
	deathEvents := w.RegisterSystemEvent[systemevent.PlayerDeath]()

	// Plugins and systems: keep the exact execution order within each phase.
	w.RegisterSystem(&system.PlayerSpawnerSystem{Tags: tags, Healths: healths}, cardinal.WithPhase(cardinal.Init))
	w.RegisterSystem(&system.AttackPlayerSystem{
		Players:     cardinal.Query2(tags, healths),
		Attacks:     attacks,
		Deaths:      deaths,
		DeathEvents: deathEvents,
	})
}
```

## Tests

Shard-level tests (DST, E2E) call the same `register` function. A test in `package main` calls
`register` directly; a test in `package main_test` or multi-shard root tests imports an exported
`Register` from a non-main package (e.g. `shards/<id>/system`).

Package tests below the shard cannot import its `register` (import cycle). Give each such
package a `registerTestTypes(w)` helper that registers what its systems touch.

## Testing one system

Use `cardinaltest.NewTestWorld` (package `github.com/argus-labs/world-engine/pkg/cardinal/cardinaltest`)
to run systems in ordinary Go unit tests without NATS or snapshot storage:

```go
func TestAttackKillsPlayer(t *testing.T) {
	w := cardinaltest.NewTestWorld(t, registerTestTypes)

	tags := w.Component[component.PlayerTag]()
	healths := w.Component[component.Health]()

	bob := w.Create()
	tags.Set(bob, component.PlayerTag{Nickname: "bob"})
	healths.Set(bob, component.Health{HP: 10})

	w.SendCommand("alice", system.AttackPlayerCommand{Target: "bob", Damage: 10})
	w.RunSystem(system.NewAttackPlayerSystem(w.World))

	assert.False(t, w.Alive(bob))
	assert.Equal(t, []systemevent.PlayerDeath{{Nickname: "bob"}},
		w.Emitted[systemevent.PlayerDeath]())
}
```

| Old test harness / v0.18 `TestWorld`                                                                     | Current `NewTestWorld`                                                        |
| -------------------------------------------------------------------------------------------------------- | ----------------------------------------------------------------------------- |
| `cardinal.NewWorld` with `StorageTypeNop` and `t.Setenv`                                                 | `cardinaltest.NewTestWorld(t, setup)`. Reads no env and connects to nothing.  |
| `cardinal.NewTestWorld`, `TestWorld`, `RequireDeterministic`, `RunDST`, `RunE2E`, `Sent`, `ShardCommand` | Same names in `github.com/argus-labs/world-engine/pkg/cardinal/cardinaltest`. |
| Reflection on unexported `world` / `commands` fields                                                     | Delete it. `NewTestWorld` runs `Init` systems and provides `w.SendCommand`.   |
| `w.Command(player, cmd)` (v0.18)                                                                         | `w.SendCommand(player, cmd)`                                                  |
| `w.EmitSystemEvent(ev)` (v0.18)                                                                          | `w.SystemEvent[SE]().Emit(ev)`                                                |
| `w.Create[A]()` / `e.Set(c)` (v0.18)                                                                     | `id := w.Create()` + `w.Component[C]().Set(id, c)`                            |
| `e.Get[C]()` / `e.Alive()` (v0.18)                                                                       | `w.Component[C]().MustGet(id)` / `w.Alive(id)`                                |
| `w.RunSystem(&S{})` / inline system                                                                      | `w.RunSystem(s)` or `w.RunFunc(func(w *cardinal.World) { ... })`              |
| Observer system collecting events / system events                                                        | `w.Events[E]()`, `w.Emitted[SE]()`, `w.ShardCommands[C]()`                    |

Rules:

- Setup must register every type the system touches. `RunSystem` and `RunFunc` register nothing,
  and the system passed to `RunSystem` need not be registered.
- `NewTestWorld` runs every `Init` system setup registered, plugin `Init` systems included.
- `w.SendCommand` fails the test for an unregistered command. The command reaches the next step
  only, and any step drains it.
- Each step encodes events, shard commands, and world state as production does, checks for stale
  `*T` writes on freed slots (in non-release builds), and checks for aliased mutable slices, maps,
  or pointers across components.
- The clock is the tick height: a step runs at `time.Unix(height, 0)`, one second per step.
- `w.StartGame()` fails the test.
- Use `cardinaltest.RequireDeterministic(t, setup, script)` to verify determinism across two fresh
  worlds.

## Rules

- Every `Register*` panics after `StartGame`, including from inside an `Init` system.
- Re-registering the same type is idempotent and returns the existing handle.
- Two distinct Go types with the same component, event, or system-event wire name panic at
  registration. Plugin names are reserved too (e.g. physics2d `transform_2d`, `velocity_2d`,
  `physics_body_2d`, `physics_singleton_tag`, `active_contacts`).
- Unnamed generic instantiations (e.g. `Box[int]`) panic at registration unless they implement
  `cardinal.Named` (`Name() string`).
- Registration validates component, command, and event types: interfaces, channels, funcs, and
  recursive mutable pointer/slice/map cycles are rejected at registration.

## Errors

| You see                                                                      | Fix                                                                            |
| ---------------------------------------------------------------------------- | ------------------------------------------------------------------------------ |
| `undefined: cardinal.RegisterSystem` / `RegisterSystemV2` / `RegisterPlugin` | Method on `w` (`w.RegisterSystem`, `w.AddSystem`, `w.RegisterPlugin`)          |
| `w.Command undefined` / wrong type on `TestWorld`                            | `w.SendCommand(player, cmd)` (for sending) vs `w.Command[T]()` (handle lookup) |
| `system *X is nil; register a constructed instance`                          | Pass `&X{}`, not a nil pointer                                                 |
| `zero Component[T] handle` / `zero Command[T] handle`                        | Initialize handle from `w.Register*` or `w.Component[T]()` etc.                |
| `event name "..." already registered for ...`                                | Give one of the colliding event types a unique `Name()`                        |
