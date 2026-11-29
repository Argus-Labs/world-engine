# Systems

A system is either a function `func(w *cardinal.World)` registered with `w.AddSystem(fn, opts...)`
or a struct with `Run(w *cardinal.World)` registered with `w.RegisterSystem(&S{}, opts...)`.
Store typed handles (`Component[T]`, `Command[T]`, `Event[T]`, `SystemEvent[T]`) and prebuilt
queries (`PairQuery[A, B]`, etc.) as struct fields or close over them in `AddSystem`.

## Recipe for one system

1. Give the system struct fields for the `Component[T]`, `Command[T]`, `Event[T]`,
   `SystemEvent[T]` handles (or `PairQuery`/`TripleQuery`/`QuadQuery`) it touches — or write a
   constructor `NewXSystem(w *cardinal.World)` that looks them up via `w.Component[T]()`,
   `w.Command[T]()`, `w.Event[T]()`, `w.SystemEvent[T]()`.
2. Rewrite `w.Commands[T]()` -> `s.Cmds.All()`, `w.Broadcast(e)` -> `s.Evts.Broadcast(e)`,
   `w.SendTo(p, e)` -> `s.Evts.SendTo(p, e)`, `w.EmitSystemEvent(e)` -> `s.SysEvts.Emit(e)`,
   `w.SystemEvents[T]()` -> `s.SysEvts.All()`.
3. Rewrite entity/query operations to use component handles and `Query`/`Query2`–`Query4`
   (references/entities.md).

Before (v0.17 / v0.18):

```go
type AttackPlayerSystem struct{}

func (s *AttackPlayerSystem) Run(w *cardinal.World) {
	players := w.Exact[Player]()
	for cmd := range w.Commands[AttackPlayerCommand]() {
		attacker, ok := cmd.Player()
		if !ok {
			continue
		}
		for player := range players.Iter() {
			tag := player.Get[component.PlayerTag]()
			// ...
			player.Destroy()
			w.SendTo(attacker, event.PlayerDeath{Nickname: tag.Nickname})
			w.EmitSystemEvent(systemevent.PlayerDeath{Nickname: tag.Nickname})
		}
	}
}
```

After (current):

```go
type AttackPlayerSystem struct {
	Players     cardinal.PairQuery[component.PlayerTag, component.Health]
	Attacks     cardinal.Command[AttackPlayerCommand]
	Deaths      cardinal.Event[event.PlayerDeath]
	DeathEvents cardinal.SystemEvent[systemevent.PlayerDeath]
}

func NewAttackPlayerSystem(w *cardinal.World) *AttackPlayerSystem {
	tags := w.Component[component.PlayerTag]()
	healths := w.Component[component.Health]()
	return &AttackPlayerSystem{
		Players:     cardinal.Query2(tags, healths).Exact(),
		Attacks:     w.Command[AttackPlayerCommand](),
		Deaths:      w.Event[event.PlayerDeath](),
		DeathEvents: w.SystemEvent[systemevent.PlayerDeath](),
	}
}

func (s *AttackPlayerSystem) Run(w *cardinal.World) {
	for cmd := range s.Attacks.All() {
		attacker, ok := cmd.Player()
		if !ok {
			continue
		}
		for id, p := range s.Players.All() {
			nickname := p.A.Nickname
			// ...
			w.Destroy(id)
			s.Deaths.SendTo(attacker, event.PlayerDeath{Nickname: nickname})
			s.DeathEvents.Emit(systemevent.PlayerDeath{Nickname: nickname})
		}
	}
}
```

## Mapping

| v0.16.7 / v0.17–v0.18                                               | Current API                                                                  |
| ------------------------------------------------------------------- | ---------------------------------------------------------------------------- |
| `state.Logger()` / `w.Logger()`                                     | `w.Logger()`                                                                 |
| `state.Tick()` / `w.TickHeight()`                                   | `w.TickHeight()` (never `w.Tick(ts)`: that advances the world)               |
| `state.Timestamp()` / `w.Timestamp()`                               | `w.Timestamp()`                                                              |
| `state.SendToShard(to, cmd)` / `w.SendToShard(to, cmd)`             | `w.SendToShard(to, cmd)` (must pass a command struct, not a primitive)       |
| `w.Commands[T]()` / `WithCommand[T].Iter()`                         | `s.Cmds.All()` (`cmd.Payload`, `cmd.Player()`, `cmd.Shard()`, `cmd.Sender()`) |
| `w.Broadcast(e)` / `WithEvent[T].Broadcast(e)`                      | `s.Evts.Broadcast(e)`                                                        |
| `w.SendTo(p, e)` / `WithEvent[T].SendTo(p, e)`                      | `s.Evts.SendTo(p, e)` (panics if `p == ""`, including in release builds)     |
| `w.EmitSystemEvent(e)` / `WithSystemEventEmitter[T].Emit(e)`        | `s.SysEvts.Emit(e)`                                                          |
| `w.SystemEvents[T]()` / `WithSystemEventReceiver[T].Iter()`         | `s.SysEvts.All()`                                                            |
| `w.Contains[A]()` / `w.Exact[A]()`                                  | `cardinal.Query` / `Query2` / `Query3` / `Query4` (references/entities.md)   |
| `w.RegisterSystem(&S{}, cardinal.WithHook(cardinal.PreUpdate))`     | `w.RegisterSystem(&S{}, cardinal.WithPhase(cardinal.PreUpdate))`             |
| (new) inline closure system                                         | `w.AddSystem(func(w *cardinal.World) { ... }, cardinal.WithName("..."))`     |

## Gotchas

- Cache handles during setup rather than calling `w.Component[T]()`, `w.Command[T]()`,
  `w.Event[T]()`, or `w.SystemEvent[T]()` inside hot inner loops: those lookup helpers perform a
  registry lookup on each call.
- Pass `cardinal.WithName("my-system")` on `AddSystem` or `RegisterSystem` to give a system an
  explicit name in traces and logs (otherwise `RegisterSystem` uses `%T` and `AddSystem` uses the
  function's runtime name).
- A value-receiver `Run` loses any state mutated on the system struct between ticks; use pointer
  receivers.
- State kept on the system struct lives outside the ECS and outside snapshots. Keep game state in
  components.

## Errors

| You see                                                                    | Fix                                                                      |
| -------------------------------------------------------------------------- | ------------------------------------------------------------------------ |
| `w.Commands undefined` / `w.Broadcast undefined` / `w.SendTo undefined`    | Use `Command[T]`, `Event[T]`, `SystemEvent[T]` handles                   |
| `w.EmitSystemEvent undefined` / `w.SystemEvents undefined`                 | Use `SystemEvent[T]` handle (`Emit` / `All`)                             |
| `undefined: cardinal.BaseCommand` / `cardinal.BaseEvent`                   | Delete the embed; commands and events are plain structs                  |
| panic `zero Command[T] handle` / `zero Event[T] handle`                    | Initialize handle from `w.Register*` or `w.Command[T]()` / `w.Event[T]()` |
| panic `SendToShard: ... must be a struct`                                  | Pass a command struct value, not a pointer or primitive                  |
