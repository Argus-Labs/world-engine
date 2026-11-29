# Plugins

`cardinal.RegisterPlugin(world, p)` is `w.RegisterPlugin(p)`. Each plugin registers its own
components, commands, and system events, so do not reuse their names (panic). Re-registering
the same type is idempotent. One plugin instance per world: registering the same instance twice
panics.

Systems that need a plugin get it as a struct field, set in `register` (or capture it in an
`AddSystem` closure). There are no process-global plugin handles.

## lobby

- Registration is `w.RegisterPlugin(lobby.NewPlugin(cfg))`.
- `lobby/system` no longer exports `SetConfig`, `SetProvider`, the function systems, or their
  state types. Do not construct `&system.LobbySystem{}` yourself: register `lobby.NewPlugin`.
- A game shard that receives session starts must call
  `w.RegisterCommand[lobby.NotifySessionStartCommand]()` and read it from the returned
  `cardinal.Command[lobby.NotifySessionStartCommand]` handle (`All()`). Sending
  `NotifySessionEndCommand` back with `w.SendToShard` needs no registration.
- Game code that reads `lobby.Component` uses `w.Component[lobby.Component]()` (e.g.
  `lobbies.All()`, `lobbies.Get(id)`).

## physics2d

- Registration is `w.RegisterPlugin(physics2d.NewPlugin(cfg))`.
- Queries are `*Plugin` methods: `p.Raycast`, `p.OverlapAABB`, `p.CircleSweep`, `p.Reset`,
  `p.Engine`, `p.BodyID`, `p.ShapeIDs`. Keep the plugin in a variable and give each querying
  system a `Physics *physics2d.Plugin` field.
- Contact events: obtain the typed handle `w.SystemEvent[physics2d.ContactBeginEvent]()`
  (and `ContactEndEvent`, `TriggerBeginEvent`, `TriggerEndEvent`) and iterate `.All()`.
- Order: an `Init` spawner that the first physics rebuild must see is registered before
  `RegisterPlugin`. Call `physics2d.RegisterComponents(w)` first if you need typed
  `Component[T]` handles before `RegisterPlugin`; `RegisterPlugin` registering them again is a
  no-op.
- Component shapes: `PhysicsBody2D.Shapes` (`[]ColliderShape`), `ColliderShape.ChainPoints`
  (`[]Vec2`), and `ActiveContacts.Pairs` (`[]ContactPair`) are plain Go slices (no longer
  `immutable.Slice[T]`). Mutate them directly through `*PhysicsBody2D` / `*ActiveContacts`, and
  never share a backing slice between two entities (`NewPhysicsBody2D` clones both `Shapes` and
  each shape's `ChainPoints`). `ColliderShape.Vertices` is `[8]Vec2` plus `VertexCount`; build
  polygons with `.WithVertices(...)`. More than 8 vertices fails `Validate`.
- Starting from v0.16.4: the package functions `physics2d.Raycast` and friends are gone.
  See `references/older-versions.md`.
