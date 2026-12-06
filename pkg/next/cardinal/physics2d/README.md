# physics2d

2D rigid-body physics for a Cardinal shard, on the Go port of Box2D v3 in
[`pkg/box2d`](../../../box2d).

The reference is the package documentation: `go doc ./pkg/next/cardinal/physics2d`, or
[doc.go](doc.go). It says what is simulated, where the step belongs among a game's systems, why
the Box2D world is a cache and what a rebuild of it costs, and every type documents its own
fields and limits. This file does not repeat it. It shows how to do the usual things.

The Go in this file is the code of [readme_test.go](readme_test.go), where it is compiled and
run under names that start with `readme` (`Hero` here is `readmeHero` there).

## Adding the module

```go
shard, err := cardinal.NewShard(cardinal.ShardOptions{TickRate: 60},
	physics2d.Module(physics2d.Config{Gravity: physics2d.Vec2{Y: -10}}),
	game.Module(),
)
```

- `Config` has no tick rate to keep in step with the shard's: the step advances Box2D by one tick
  of the shard, whatever its rate.
- Where the module stands in the list decides what runs before the step and what runs after it:
  see "Where the step runs" in the package documentation. A shard that declares stages names the
  step's stage in `Config.Stage`.
- A shard takes the module once. A `ModuleDef` holds no simulation state, so one value can be
  given to several shards, and two shards in one process simulate independently.

## Giving an entity a body

An entity is simulated while it has a `Transform2D`, a `Velocity2D` and a `PhysicsBody2D`. A
system that spawns bodies holds the three tables:

```go
type spawn struct {
	Entities   cardinal.Entities
	Heroes     cardinal.Write[Hero]
	Transforms cardinal.Write[physics2d.Transform2D]
	Velocities cardinal.Write[physics2d.Velocity2D]
	Bodies     cardinal.Write[physics2d.PhysicsBody2D]
}

func (s spawn) Run(cardinal.Tick) {
	// A dynamic circle. An entity needs all three components to be simulated.
	ball := s.Entities.Spawn(cardinal.HostIdentity)
	s.Heroes.Set(ball, Hero{})
	s.Transforms.Set(ball, physics2d.Transform2D{Position: physics2d.Vec2{X: 0, Y: 10}})
	s.Velocities.Set(ball, physics2d.Velocity2D{})
	s.Bodies.Set(ball, physics2d.NewPhysicsBody2D(physics2d.BodyTypeDynamic, physics2d.ColliderShape{
		ShapeType:    physics2d.ShapeTypeCircle,
		Radius:       0.5,
		Density:      1,
		Friction:     0.3,
		Restitution:  0.2,
		CategoryBits: catPlayer,
		MaskBits:     catWorld,
	}))

	// A static box: world geometry. Its top is at y = 0.
	floor := s.Entities.Spawn(cardinal.HostIdentity)
	s.Transforms.Set(floor, physics2d.Transform2D{Position: physics2d.Vec2{X: 0, Y: -1}})
	s.Velocities.Set(floor, physics2d.Velocity2D{})
	s.Bodies.Set(floor, physics2d.NewPhysicsBody2D(physics2d.BodyTypeStatic, physics2d.ColliderShape{
		ShapeType:    physics2d.ShapeTypeBox,
		HalfExtents:  physics2d.Vec2{X: 25, Y: 1},
		Friction:     0.5,
		CategoryBits: catWorld,
		MaskBits:     catWorld | catPlayer,
	}))
}
```

`catWorld` and `catPlayer` are the game's own bits (`1 << 0`, `1 << 1`). The ball comes to rest
half a metre above the floor's top, its radius.

Two mistakes are easy to make here, and neither is reported:

- A `PhysicsBody2D` written as a struct literal is inactive, asleep and without gravity. Use
  `NewPhysicsBody2D`.
- A shape whose `CategoryBits` or `MaskBits` is zero collides with nothing, and passes
  `Validate`. Set both on every shape.

A body whose numbers `Validate` refuses is different: it is logged once, through the shard's
log, and left out of the simulation until its components change.

## Shapes

`PhysicsBody2D.Shapes` is a list. Each shape has its own offset and rotation on the body, its own
material and its own filter, so a body with several is a compound body. Shape `i` is collider
slot `i`, and contact signals and query hits name a shape by that number: deleting or inserting
a shape renumbers the ones after it.

To change a shape, change the list and write the component. `Write.Mut` gives the row itself,
so the edit is the write; with `Get`, which returns a copy, finish with `Set`:

```go
pb := s.Bodies.Mut(hero)
shape := pb.Shapes.At(0)
shape.Friction = 0.9
pb.Shapes.Set(0, shape)
```

The next step applies the edit.

A convex polygon keeps its vertices in a fixed array of `MaxPolygonVertices` (8), with
`VertexCount` saying how many are in use. Build one with `WithVertices`, and read the vertices
back with `PolygonVertices`:

```go
wedge := physics2d.ColliderShape{
	ShapeType:    physics2d.ShapeTypeConvexPolygon,
	Density:      1,
	Friction:     0.4,
	CategoryBits: catWorld,
	MaskBits:     catWorld | catPlayer,
}.WithVertices(
	physics2d.Vec2{X: 0, Y: 0},
	physics2d.Vec2{X: 2, Y: 0},
	physics2d.Vec2{X: 1, Y: 1.5},
)
```

Given more than eight vertices, `WithVertices` neither truncates nor panics: it returns a shape
that fails `Validate` with `vertex_count: must be between 0 and 8, got 9`.

A chain has no upper bound on its points, so `ChainPoints` is a list, built with
`cardinal.ListOf`. It needs at least four points; with fewer, `Validate` says
`chain_points: a chain needs at least 4 points, got 3`. A chain is solid on one side only. Points
that run right to left put the solid side on top:

```go
ledge := physics2d.ColliderShape{
	ShapeType:    physics2d.ShapeTypeStaticChain,
	Friction:     0.6,
	CategoryBits: catWorld,
	MaskBits:     catWorld | catPlayer,
	ChainPoints: cardinal.ListOf(
		physics2d.Vec2{X: 6, Y: 0},
		physics2d.Vec2{X: 2, Y: 0},
		physics2d.Vec2{X: -2, Y: 0},
		physics2d.Vec2{X: -6, Y: 0},
	),
}
```

## Queries

A system that holds a `physics2d.Query` can call `Raycast`, `OverlapAABB` and `CircleSweep`. This
one runs after the step and asks whether there is ground just under each hero:

```go
type groundCheck struct {
	Physics    physics2d.Query
	Heroes     cardinal.Write[Hero]
	Transforms cardinal.Read[physics2d.Transform2D]
}

func (s groundCheck) Run(cardinal.Tick) {
	// What a shape of category catPlayer would collide with among the catWorld shapes: the
	// hero's own circle is not one of them, so the ray does not hit it.
	ground := physics2d.QueryFilter{CategoryBits: catPlayer, MaskBits: catWorld}

	for hero := range s.Heroes.All() {
		at, _ := s.Transforms.Get(hero)
		below := physics2d.Vec2{X: at.Position.X, Y: at.Position.Y - 0.6}

		hit := s.Physics.Raycast(physics2d.RaycastRequest{Origin: at.Position, End: below, Filter: &ground})
		s.Heroes.Mut(hero).Grounded = hit.Hit
	}
}
```

A query never finds "no world yet". If the shard dropped the Box2D world since the last step,
the query builds it from the tables first: see "The Box2D world is a cache" in the package
documentation.

A query leaves sensors out unless its filter sets `IncludeSensors`.

## Contact signals

The step sends `ContactBegin`, `ContactEnd`, `TriggerBegin` and `TriggerEnd`. A system scheduled
after the step receives them; one scheduled before it is refused when the shard is built. Each
carries both entities and both collider slots, so the shape that was hit can be looked up:

```go
type landings struct {
	Begin  cardinal.Recv[physics2d.ContactBegin]
	Heroes cardinal.Write[Hero]
	Bodies cardinal.Read[physics2d.PhysicsBody2D]
}

func (s landings) Run(cardinal.Tick) {
	for hit := range s.Begin.All() {
		// A is the lower entity of the two, whichever moved: look at both ends.
		s.landed(hit.EntityA, hit.EntityB, hit.ShapeB)
		s.landed(hit.EntityB, hit.EntityA, hit.ShapeA)
	}
}

// landed records, if e is a hero, the shape of the other body it ran into.
func (s landings) landed(e, other cardinal.Entity, shape int) {
	hero := s.Heroes.Mut(e)
	if hero == nil {
		return
	}

	if pb, ok := s.Bodies.Get(other); ok {
		hero.Landings++
		hero.Surface = pb.Shapes.At(shape).Friction
	}
}
```

- The signals are not events: no client receives them. To show a hit to clients, emit an event
  of the game's own from the system that receives the signal.
- There is one Begin and one End for each pair of collider slots. A chain is one slot however many
  segments it has: a body that moves along it from one segment to the next gets no second Begin,
  and the End comes when it touches none of them.
- When an End arrives because the other entity was destroyed, that entity's rows are gone. The
  signal still carries both shapes' filters.

## No access to the Box2D world

The plugin this module replaces handed out its Box2D world (`Engine()`, `BodyID`, `ShapeIDs`) and
had a `Reset`. The module has none of them. The Box2D world is a cache the shard drops and
rebuilds, so nothing outside the module may hold it or an id from it, and a game never has to
reset it: a state that is loaded or restored is simulated from its tables.

The plugin's README reached for `Engine()` to find the sensors in a box; `OverlapAABB` with
`QueryFilter.IncludeSensors` does that. What the three queries do not answer has no API: a body's
mass, whether a point is inside a shape, casts of shapes other than a circle.

## What the tests pin

Behaviour a game can rely on, each with the test that holds it:

- Lengths are metres, and `Validate`'s limits assume so. A ball of 1 cm radius, boxes 10 m and
  100 m wide, and a ball 6 km from the origin all settle normally (`TestStability`).
- Two shapes that touch share one friction, `sqrt(a*b)`, and one restitution, `max(a, b)`
  (`TestMaterial`).
- Box2D clamps linear speed to 400 m/s. `Validate` accepts a faster `Velocity2D`; the step slows
  it down (`TestFlags`).
- A fast body does not pass through a thin static wall, and needs no `Bullet` for that. With
  `Bullet` it stops at a thin kinematic wall too (`TestFlags`).
- `Transform2D.Rotation` comes back from the step within `[-pi, pi]` (`TestCompound`).
- The step writes `Awake` for a manual body as it does for any other, and never its
  `Transform2D` or `Velocity2D`: a manual body's velocity is the game's own number
  (`TestRestoreFromEncodedSnapshot`).
- On the wire the module's types are `physics2d.Transform2D`, `physics2d.Velocity2D` (both
  public), `physics2d.PhysicsBody2D` and the singleton `physics2d.ActiveContacts` (both
  private). The codec fills in no defaults: a field that is zero is not written and reads back as
  zero (`TestWireSchema`, `TestWireRoundTrip`).
