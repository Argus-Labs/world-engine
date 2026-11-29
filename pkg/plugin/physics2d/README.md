# physics2d

Box2D v3–backed 2D physics plugin for Cardinal, powered by the pure-Go
Box2D port in [`pkg/box2d`](../../box2d). All simulation state lives in the
plugin instance's engine world; Cardinal drives it through three ECS
components attached to the entities you want simulated.

Registration:

```go
w, err := cardinal.NewWorld(cardinal.WorldOptions{TickRate: 60})
if err != nil {
    panic(err)
}
physics := physics2d.NewPlugin(physics2d.Config{
    Gravity:      physics2d.Vec2{X: 0, Y: -9.8},
    TickRate:     60, // match WorldOptions.TickRate
    SubStepCount: 4,
})
w.RegisterPlugin(physics)
w.StartGame()
```

`RegisterPlugin` registers the physics components and the plugin's `Init` and `PreUpdate`
systems. Systems in one phase run in registration order, so a game system that must run
**before** the plugin's (for example an `Init` spawner whose bodies the first rebuild should
see) is registered before `RegisterPlugin`. If your system reads or writes physics components,
call `physics2d.RegisterComponents(w)` first to get typed `cardinal.Component[T]` handles
before wiring your system — `RegisterPlugin` registering them again is a no-op, and every
`Register*` call panics once the world has started.

```go
physics2d.RegisterComponents(w)
w.RegisterSystem(&spawnBodiesSystem{
    transforms: w.Component[physics2d.Transform2D](),
    velocities: w.Component[physics2d.Velocity2D](),
    bodies:     w.Component[physics2d.PhysicsBody2D](),
}, cardinal.WithPhase(cardinal.Init))
w.RegisterPlugin(physics)
```

Keep the `*physics2d.Plugin` value: queries, `Engine`, and `Reset` are
methods on it. All simulation state belongs to that instance — the package
holds no globals, and multiple plugin instances in one process simulate
fully independently.

## Enrolling an entity into physics

An entity participates in the simulation when it carries **all three** of
these components. Missing any one → the reconciler skips the entity and no
body is created in the engine.

| Component | Purpose |
|---|---|
| [`Transform2D`](component/spatial.go) | World-space position + rotation (authoritative pose) |
| [`Velocity2D`](component/spatial.go) | Linear + angular velocity |
| [`PhysicsBody2D`](component/physics_body.go) | Body kind, damping, flags, and the compound collider (`Shapes`) |

Use the `NewPhysicsBody2D` constructor — bare struct literals leave
`Active`, `Awake`, `SleepingAllowed` at `false` and `GravityScale` at `0`,
which produces an inactive, sleeping, gravity-less body.

### Example: a dynamic circle

```go
import (
    "github.com/argus-labs/world-engine/pkg/cardinal"
    "github.com/argus-labs/world-engine/pkg/plugin/physics2d"
)

func spawnBall(
    w *cardinal.World,
    transforms cardinal.Component[physics2d.Transform2D],
    velocities cardinal.Component[physics2d.Velocity2D],
    bodies cardinal.Component[physics2d.PhysicsBody2D],
) cardinal.EntityID {
    id := w.Create()
    transforms.Set(id, physics2d.Transform2D{
        Position: physics2d.Vec2{X: 0, Y: 10},
        Rotation: 0,
    })
    velocities.Set(id, physics2d.Velocity2D{
        Linear:  physics2d.Vec2{X: 0, Y: 0},
        Angular: 0,
    })
    bodies.Set(id, physics2d.NewPhysicsBody2D(
        physics2d.BodyTypeDynamic,
        physics2d.ColliderShape{
            ShapeType:    physics2d.ShapeTypeCircle,
            Radius:       0.5,
            Density:      1.0,
            Friction:     0.3,
            Restitution:  0.2,
            CategoryBits: 0x0001,
            MaskBits:     0xFFFF,
        },
    ))
    return id
}
```

### Example: a static box (world geometry)

```go
ground := w.Create()
transforms.Set(ground, physics2d.Transform2D{Position: physics2d.Vec2{X: 0, Y: 0}})
velocities.Set(ground, physics2d.Velocity2D{})
bodies.Set(ground, physics2d.NewPhysicsBody2D(
    physics2d.BodyTypeStatic,
    physics2d.ColliderShape{
        ShapeType:    physics2d.ShapeTypeBox,
        HalfExtents:  physics2d.Vec2{X: 25, Y: 1},
        Friction:     0.5,
        CategoryBits: 0x0002,
        MaskBits:     0xFFFF,
    },
))
```

### Body-type cheat sheet

- **`BodyTypeStatic`** — immovable world geometry. No writeback.
- **`BodyTypeDynamic`** — full simulation: forces, gravity, collisions. Writeback updates `Transform2D`/`Velocity2D` each tick.
- **`BodyTypeKinematic`** — velocity-driven; Box2D integrates position. Writeback on.
- **`BodyTypeManual`** — gameplay owns position/velocity; Box2D is used only for contact detection. No writeback; the reconciler pushes ECS → Box2D each tick. Use for characters/enemies driven by input or AI.

### Compound colliders

`PhysicsBody2D.Shapes` is a plain Go slice (`[]ColliderShape`) — each entry is a
child fixture with its own `LocalOffset`, `LocalRotation`, material, and filter.
Shape identity is by index (slot `i` in `Shapes` ↔ fixture slot `i`), so don't
reorder shapes after creation if you care about per-shape references in contact
events.

Mutate `Shapes` directly through the `*PhysicsBody2D` pointer returned by the
component handle (no `Set` call needed). Do not share the same backing slice
between two entities:

```go
pb := bodies.MustGet(eid)
pb.Shapes[0].Friction = 0.9
```

### Polygon vertices

A convex polygon's vertices live in a fixed `[MaxPolygonVertices]Vec2` array
with `VertexCount` saying how many slots are live — the same shape
`box2d.Polygon` uses, and the same bound (8) Box2D compiles in. Build one with
`WithVertices`, which sets the count and zeroes the unused tail:

```go
tri := physics2d.ColliderShape{
    ShapeType:    physics2d.ShapeTypeConvexPolygon,
    Density:      1,
    Friction:     0.4,
    CategoryBits: 0xFFFF,
    MaskBits:     0xFFFF,
}.WithVertices(
    physics2d.Vec2{X: 0, Y: 0},
    physics2d.Vec2{X: 2, Y: 0},
    physics2d.Vec2{X: 1, Y: 1.5},
)
```

Past `MaxPolygonVertices`, `WithVertices` returns a shape that fails `Validate`
(`vertex_count: must be between 0 and 8`) rather than truncating or panicking —
an over-long polygon is a bad asset, and the reconciler refuses the fixture the
same way it refuses any other bad geometry. `PolygonVertices()` reads back the
live prefix. A chain has no such bound, so `ChainPoints` is a plain `[]Vec2`.

## Built-in queries

Use these first; they cover most needs:

- `(*physics2d.Plugin).Raycast(RaycastRequest) RaycastResult`
- `(*physics2d.Plugin).OverlapAABB(AABBOverlapRequest) AABBOverlapResult`
- `(*physics2d.Plugin).CircleSweep(CircleSweepRequest) CircleSweepResult`

All three return zero results when no engine world exists yet (e.g. before
the first reconcile, or right after `Plugin.Reset`).

## Custom read-only queries via `Engine()`

If you need to *read* something the built-in queries don't cover (shape casts,
custom query filters, sensor-only overlap, contact walks, body/shape
inspection, debug draw), call the pure-Go engine directly.
[`(*physics2d.Plugin).Engine()`](plugin.go) returns the underlying
[`*box2d.World`](../../box2d), or `nil` when no world exists (before the first
`PreUpdate` reconcile and after `Plugin.Reset`).

`Engine()` is a **read-only escape hatch, not an extension point.** The
reconciler owns body and shape lifecycle and derives it from the ECS
components every tick, so engine-side mutations do not survive: changes to
solver-owned state (transform, velocity, shape geometry, filters, body flags)
are overwritten on the next reconcile, and bodies/shapes/joints you create
directly on the engine are untracked and are destroyed by any rebuild
(`Plugin.Reset`, snapshot restore, or a structural component change). Make
changes that must persist through the ECS components instead.

### Entity → engine object lookup

`Engine()` alone gives you a world with no way back to your entities. Two
lookups close that gap:

- `(*physics2d.Plugin).BodyID(cardinal.EntityID) (box2d.BodyID, bool)`
- `(*physics2d.Plugin).ShapeIDs(cardinal.EntityID) ([]box2d.ShapeID, bool)`

Both return `ok == false` when no world exists or the entity has no body yet.
`ShapeIDs` is indexed by collider slot (slot `i` ↔ `PhysicsBody2D.Shapes[i]`)
and returns a copy you own. The ids are valid only until the next tick's
reconcile, which may destroy and recreate the body — look them up again each
tick rather than caching them.

```go
// Read the solver's mass and per-shape contact state for one entity.
func InspectMass(physics *physics2d.Plugin, id cardinal.EntityID) (float64, bool) {
    w := physics.Engine()
    if w == nil {
        return 0, false // no world yet: before init or after Plugin.Reset
    }
    bodyID, ok := physics.BodyID(id)
    if !ok {
        return 0, false // entity has no body this tick
    }
    return w.BodyMass(bodyID), true
}

// Does any of this entity's shapes contain the point? (query, not mutation)
func ContainsPoint(physics *physics2d.Plugin, id cardinal.EntityID, p box2d.Vec2) bool {
    w := physics.Engine()
    if w == nil {
        return false
    }
    shapeIDs, ok := physics.ShapeIDs(id)
    if !ok {
        return false
    }
    for _, shapeID := range shapeIDs {
        if w.ShapeTestPoint(shapeID, p) {
            return true
        }
    }
    return false
}
```

### Userdata encoding

The plugin stuffs identity into Box2D userdata (see
[internal/create.go](internal/create.go)):

- **Body userdata** = the full 64-bit entity ID: `cardinal.EntityID(w.BodyUserData(bodyID))`.
  Do not narrow it to `uint32`, which drops the generation.
- **Shape userdata** = shape slot index (the index into
  `PhysicsBody2D.Shapes`): `int(uint32(w.ShapeUserData(shapeID)))`.

So inside any engine callback you can recover the ECS entity with one line.

### Example: custom AABB overlap that returns every hit, including sensors

```go
package myphysics

import (
    "github.com/argus-labs/world-engine/pkg/box2d"
    "github.com/argus-labs/world-engine/pkg/cardinal"
    "github.com/argus-labs/world-engine/pkg/plugin/physics2d"
)

func OverlapAll(physics *physics2d.Plugin, minX, minY, maxX, maxY float64) []cardinal.EntityID {
    w := physics.Engine()
    if w == nil {
        return nil // no world yet: before init or after Plugin.Reset
    }
    var out []cardinal.EntityID
    aabb := box2d.AABB{
        LowerBound: box2d.Vec2{X: minX, Y: minY},
        UpperBound: box2d.Vec2{X: maxX, Y: maxY},
    }
    w.OverlapAABB(aabb, box2d.DefaultQueryFilter(), func(shapeID box2d.ShapeID, _ any) bool {
        bodyID := w.ShapeBody(shapeID)
        out = append(out, cardinal.EntityID(w.BodyUserData(bodyID)))
        return true // keep going
    }, nil)
    return out
}
```

### Rules of engagement

- **Always nil-check `Engine()`** — it returns `nil` before the first
  `PreUpdate` reconcile and after `Plugin.Reset`. Treat `nil` as "no
  world, skip the query."
- **Reads and queries only.** Raycasts, overlaps, shape casts, sensor
  iteration, contact walks, body/shape getters — safe any time after you've
  confirmed `Engine() != nil`.
- **Mutation is not supported.** `SetBodyTransform` / `DestroyBody` / shape
  setters bypass the plugin's ECS shadow copy and are overwritten on the next
  reconcile. Write the ECS components instead; the reconciler pushes them to
  Box2D before each step.
- **Engine-created objects are not tracked.** Bodies, shapes, or joints you
  create directly on the engine are invisible to ECS and are destroyed by any
  rebuild — `Plugin.Reset`, snapshot restore, or a structural component change.
- **Don't cache the world pointer or ids across ticks.** `Engine()`,
  `BodyID`, and `ShapeIDs` are cheap; call them at the top of each query. After
  `Plugin.Reset` (e.g. snapshot restore) the old pointer refers to a destroyed
  world, and reconcile can recreate a body under a new id.

## Contact events

Contacts and triggers flow through Cardinal's system-event bus. The plugin's
own pipeline system sets the emitter each tick and flushes
`ContactBeginEvent` / `ContactEndEvent` / `TriggerBeginEvent` /
`TriggerEndEvent` each tick. The events carry both entity IDs and both
shape indices, so you can look up the exact `ColliderShape` that produced
the contact.
