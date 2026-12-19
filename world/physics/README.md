# Physics

2D rigid-body physics for World simulations, on the Go port of Box2D v3 in
[`pkg/box2d`](../../pkg/box2d).

The reference is the package documentation: `go doc ./world/physics`, or [doc.go](doc.go). It
says what is simulated, what the lifecycle hooks do on a restore, a reset and a destroy, and every
type documents its own fields and limits. This file shows how to do the usual things.

The Go in this file is the code of [readme_test.go](readme_test.go), where it is compiled and
run under names that start with `readme` (`Match` here is `readmeMatch` there).

## Adding a space

A `Space` is a plain value the game makes in its factory on a `bag.Bag` and keeps:

```go
type Match struct {
	Bag     *bag.Bag
	Poses   world.SyncMap[world.ID, physics.Transform2D]
	Physics *physics.Space
	Heroes  bag.Table[Hero]
}

func NewMatch(reg *world.Registry) *Match {
	b := bag.New(reg)
	poses := world.NewSyncMap[world.ID, physics.Transform2D](reg, "game.Pose")

	return &Match{
		Bag:   b,
		Poses: poses,
		Physics: physics.NewSpace(reg, b,
			physics.WithGravity(physics.Vec2{Y: -10}),
			physics.WithPublicTransforms(poses),
		),
		Heroes: bag.NewTable[Hero](b, "game.Hero"),
	}
}

func (m *Match) Update(ctx *world.Context) {
	contacts := m.Physics.Step(ctx)
	m.land(contacts)
	m.checkGround()
}
```

- `NewSpace` registers `physics.Transform2D`, `physics.Velocity2D` and `physics.Body2D` on `b`,
  keeps `ActiveContacts` privately on the space (persisted via `Space.Encode` / `Space.Decode`
  for `world.Snapshotter` games), and attaches `b.OnDestroy`, `reg.OnRestore` and `reg.OnReset`
  hooks so its Box2D world stays in step with the bag.
- `WithPublicTransforms` syncs created and moved body transforms into a caller-owned
  `world.SyncMap[world.ID, physics.Transform2D]` during `Step` and deletes destroyed IDs on
  `b.Destroy`. Without it, all three physics tables stay private in the bag with no duplicate
  transform copy.
- There is no tick rate to keep in step with the world's: `Step` advances Box2D by
  `ctx.Interval()`.
- A space made `WithWorkers` parks Box2D worker goroutines; the game's `Close` calls
  `Physics.Close()`.

## Giving an entity a body

An entity ID is simulated while it has a `Transform2D`, a `Velocity2D` and a `Body2D`. `Attach`
sets all three:

```go
func (m *Match) Init(ctx *world.Context) {
	// A dynamic circle.
	ball := m.Bag.Spawn(ctx)
	m.Heroes.Set(ball, Hero{})
	m.Physics.Attach(ball, physics.Transform2D{Position: physics.Vec2{X: 0, Y: 10}}, physics.Velocity2D{},
		physics.NewBody2D(physics.BodyTypeDynamic, physics.ColliderShape{
			ShapeType:    physics.ShapeTypeCircle,
			Radius:       0.5,
			Density:      1,
			Friction:     0.3,
			Restitution:  0.2,
			CategoryBits: catPlayer,
			MaskBits:     catWorld,
		}))

	// A static box: world geometry. Its top is at y = 0.
	floor := m.Bag.Spawn(ctx)
	m.Physics.Attach(floor, physics.Transform2D{Position: physics.Vec2{X: 0, Y: -1}}, physics.Velocity2D{},
		physics.NewBody2D(physics.BodyTypeStatic, physics.ColliderShape{
			ShapeType:    physics.ShapeTypeBox,
			HalfExtents:  physics.Vec2{X: 25, Y: 1},
			Friction:     0.5,
			CategoryBits: catWorld,
			MaskBits:     catWorld | catPlayer,
		}))
}
```

`catWorld` and `catPlayer` are the game's own bits (`1 << 0`, `1 << 1`). The ball comes to rest
half a metre above the floor's top, its radius.

Two mistakes are easy to make here, and neither is reported:

- A `Body2D` written as a struct literal is inactive, asleep and without gravity. Use `NewBody2D`.
- A shape whose `CategoryBits` or `MaskBits` is zero collides with nothing, and passes `Validate`.
  Set both on every shape.

A body whose numbers `Validate` refuses is different: it is logged once, through the world's log,
and left out of the simulation until its components change.

## Shapes

`Body2D.Shapes` is a slice. Each shape has its own offset and rotation on the body, its own
material and its own filter, so a body with several is a compound body. Shape `i` is collider
slot `i`, and contacts and query hits name a shape by that number: deleting or inserting a shape
renumbers the ones after it.

To change a shape, change the row. `Mut` gives a pointer to the row itself, so the edit is the
write:

```go
func (m *Match) grip(hero world.ID) {
	if pb, ok := m.Physics.Bodies.Mut(hero); ok {
		pb.Shapes[0].Friction = 0.9
	}
}
```

The next step applies the edit. (The space keeps its own copy of what it last applied, so even
an edit made in place through a slice returned by `Get` is seen.)

A convex polygon keeps its vertices in a fixed array of `MaxPolygonVertices` (8), with
`VertexCount` saying how many are in use. Build one with `WithVertices`, and read the vertices
back with `PolygonVertices`:

```go
var wedge = physics.ColliderShape{
	ShapeType:    physics.ShapeTypeConvexPolygon,
	Density:      1,
	Friction:     0.4,
	CategoryBits: catWorld,
	MaskBits:     catWorld | catPlayer,
}.WithVertices(
	physics.Vec2{X: 0, Y: 0},
	physics.Vec2{X: 2, Y: 0},
	physics.Vec2{X: 1, Y: 1.5},
)
```

Given more than eight vertices, `WithVertices` neither truncates nor panics: it returns a shape
that fails `Validate` with `vertex_count: must be between 0 and 8, got 9`.

A chain needs at least four `ChainPoints`; with fewer, `Validate` says
`chain_points: a chain needs at least 4 points, got 3`. A chain is solid on one side only. Points
that run right to left put the solid side on top:

```go
var ledge = physics.ColliderShape{
	ShapeType:    physics.ShapeTypeStaticChain,
	Friction:     0.6,
	CategoryBits: catWorld,
	MaskBits:     catWorld | catPlayer,
	ChainPoints: []physics.Vec2{
		{X: 6, Y: 0},
		{X: 2, Y: 0},
		{X: -2, Y: 0},
		{X: -6, Y: 0},
	},
}
```

## Queries

`Raycast`, `OverlapAABB` and `CircleSweep` ask the world the last step left. This asks whether
there is ground just under each hero:

```go
func (m *Match) checkGround() {
	// What a shape of category catPlayer would collide with among the catWorld shapes: the
	// hero's own circle is not one of them, so the ray does not hit it.
	ground := physics.QueryFilter{CategoryBits: catPlayer, MaskBits: catWorld}

	for hero := range m.Heroes.All() {
		at, _ := m.Physics.Transforms.Get(hero)
		below := physics.Vec2{X: at.Position.X, Y: at.Position.Y - 0.6}

		hit := m.Physics.Raycast(physics.RaycastRequest{Origin: at.Position, End: below, Filter: &ground})
		if row, ok := m.Heroes.Mut(hero); ok {
			row.Grounded = hit.Hit
		}
	}
}
```

- What the game wrote since the last step is not in the world until the next one. A space that
  has not stepped yet answers every query with nothing; after a restore it answers at once.
- A query leaves sensors out unless its filter sets `IncludeSensors`.

## Contacts

`Step` returns the `Contacts` that began and ended in it: `Begin` and `End` for solid shapes,
`TriggerBegin` and `TriggerEnd` where either shape is a sensor. Each carries both entity IDs and
both collider slots, so the shape that was hit can be looked up:

```go
func (m *Match) land(contacts physics.Contacts) {
	for _, hit := range contacts.Begin {
		// A is the lower entity ID of the two, whichever moved: look at both ends.
		m.landed(hit.EntityA, hit.EntityB, hit.ShapeB)
		m.landed(hit.EntityB, hit.EntityA, hit.ShapeA)
	}
}

// landed records, if e is a hero, the shape of the other body it ran into.
func (m *Match) landed(e, other world.ID, shape int) {
	hero, ok := m.Heroes.Mut(e)
	if !ok {
		return
	}

	if pb, found := m.Physics.Bodies.Get(other); found {
		hero.Landings++
		hero.Surface = pb.Shapes[shape].Friction
	}
}
```

- The slices belong to the space and are reused by the next `Step`.
- Contacts are not events: no client receives them. To show a hit to clients, emit an event of the
  game's own.
- There is one begin and one end for each pair of collider slots. A chain is one slot however many
  segments it has: a body that moves along it from one segment to the next gets no second begin,
  and the end comes when it touches none of them.
- When an end comes because the other entity was destroyed, that entity's rows are gone. The
  contact still carries both shapes' filters.
- A restore begins nothing that was already touching when the game snapshots `ActiveContacts`
  with `Space.Encode` / `Space.Decode`.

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
- A restore wakes every body, repeats no contact, and goes on from the tables
  (`TestRestoreDoesNotRefireContactBegin`, `TestRestoreContinuesStepping`, `TestRestoreScenario`).
- A destroyed entity's body leaves the Box2D world in the `bag.Destroy` call
  (`TestOnDestroyRemovesTheBodyAtOnce`); a reset drops the world and reports no end for the wiped
  pairs (`TestResetDropsTheWorld`).
