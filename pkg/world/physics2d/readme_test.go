package physics2d_test

import (
	"testing"

	"github.com/argus-labs/world-engine/pkg/world"
	"github.com/argus-labs/world-engine/pkg/world/physics2d"
	"github.com/stretchr/testify/require"
)

// The code README.md shows. The README prints the systems and the shapes below without the
// "readme" in their names, and the tests here run them and check what the README says they do:
// change the two together.

const (
	readmeCatWorld  uint64 = 1 << 0
	readmeCatPlayer uint64 = 1 << 1
)

// readmeHero marks the entity a player controls, and holds what the systems below find out
// about it.
type readmeHero struct {
	Grounded bool
	Landings int
	// Surface is the friction of the shape the hero last landed on.
	Surface float64
}

// readmeSpawn is an Init system: it builds the state a run starts from.
type readmeSpawn struct {
	Entities   world.Entities
	Heroes     world.Write[readmeHero]
	Transforms world.Write[physics2d.Transform2D]
	Velocities world.Write[physics2d.Velocity2D]
	Bodies     world.Write[physics2d.PhysicsBody2D]
}

func (s readmeSpawn) Run(world.Tick) {
	// A dynamic circle. An entity needs all three components to be simulated.
	ball := s.Entities.Spawn(world.HostIdentity)
	s.Heroes.Set(ball, readmeHero{})
	s.Transforms.Set(ball, physics2d.Transform2D{Position: physics2d.Vec2{X: 0, Y: 10}})
	s.Velocities.Set(ball, physics2d.Velocity2D{})
	s.Bodies.Set(ball, physics2d.NewPhysicsBody2D(physics2d.BodyTypeDynamic, physics2d.ColliderShape{
		ShapeType:    physics2d.ShapeTypeCircle,
		Radius:       0.5,
		Density:      1,
		Friction:     0.3,
		Restitution:  0.2,
		CategoryBits: readmeCatPlayer,
		MaskBits:     readmeCatWorld,
	}))

	// A static box: world geometry. Its top is at y = 0.
	floor := s.Entities.Spawn(world.HostIdentity)
	s.Transforms.Set(floor, physics2d.Transform2D{Position: physics2d.Vec2{X: 0, Y: -1}})
	s.Velocities.Set(floor, physics2d.Velocity2D{})
	s.Bodies.Set(floor, physics2d.NewPhysicsBody2D(physics2d.BodyTypeStatic, physics2d.ColliderShape{
		ShapeType:    physics2d.ShapeTypeBox,
		HalfExtents:  physics2d.Vec2{X: 25, Y: 1},
		Friction:     0.5,
		CategoryBits: readmeCatWorld,
		MaskBits:     readmeCatWorld | readmeCatPlayer,
	}))
}

// readmeGrip gives every hero a stickier first shape, once, on tick 30.
type readmeGrip struct {
	Heroes world.Read[readmeHero]
	Bodies world.Write[physics2d.PhysicsBody2D]
}

func (s readmeGrip) Run(tick world.Tick) {
	if tick.Number != 30 {
		return
	}

	for hero := range s.Heroes.All() {
		pb := s.Bodies.Mut(hero)
		shape := pb.Shapes.At(0)
		shape.Friction = 0.9
		pb.Shapes.Set(0, shape)
	}
}

// readmeGroundCheck asks, after the step, whether there is ground just under each hero.
type readmeGroundCheck struct {
	Physics    physics2d.Query
	Heroes     world.Write[readmeHero]
	Transforms world.Read[physics2d.Transform2D]
}

func (s readmeGroundCheck) Run(world.Tick) {
	// What a shape of category readmeCatPlayer would collide with among the readmeCatWorld shapes: the
	// hero's own circle is not one of them, so the ray does not hit it.
	ground := physics2d.QueryFilter{CategoryBits: readmeCatPlayer, MaskBits: readmeCatWorld}

	for hero := range s.Heroes.All() {
		at, _ := s.Transforms.Get(hero)
		below := physics2d.Vec2{X: at.Position.X, Y: at.Position.Y - 0.6}

		hit := s.Physics.Raycast(physics2d.RaycastRequest{Origin: at.Position, End: below, Filter: &ground})
		s.Heroes.Mut(hero).Grounded = hit.Hit
	}
}

// readmeLandings receives the contacts that began in this tick's step.
type readmeLandings struct {
	Begin  world.Recv[physics2d.ContactBegin]
	Heroes world.Write[readmeHero]
	Bodies world.Read[physics2d.PhysicsBody2D]
}

func (s readmeLandings) Run(world.Tick) {
	for hit := range s.Begin.All() {
		// A is the lower entity of the two, whichever moved: look at both ends.
		s.landed(hit.EntityA, hit.EntityB, hit.ShapeB)
		s.landed(hit.EntityB, hit.EntityA, hit.ShapeA)
	}
}

// landed records, if e is a hero, the shape of the other body it ran into.
func (s readmeLandings) landed(e, other world.Entity, shape int) {
	hero := s.Heroes.Mut(e)
	if hero == nil {
		return
	}

	if pb, ok := s.Bodies.Get(other); ok {
		hero.Landings++
		hero.Surface = pb.Shapes.At(shape).Friction
	}
}

// readmeGame is the game's module. It is listed after the physics module, so its systems run after
// the step: they see this tick's contacts, and what they write is applied by the next step.
func readmeGame() world.ModuleDef {
	return world.Module("game",
		world.Component[readmeHero](),
		world.Init[readmeSpawn](),
		world.System[readmeGrip](),
		world.System[readmeGroundCheck](),
		world.System[readmeLandings](),
	)
}

func TestReadme(t *testing.T) {
	t.Parallel()

	shard, err := world.NewShard(world.ShardOptions{TickRate: 60},
		physics2d.Module(physics2d.Config{Gravity: physics2d.Vec2{Y: -10}}),
		readmeGame(),
	)
	require.NoError(t, err)

	heroes := make([]world.Entity, 0, 1)

	for hero := range shard.OwnedBy(world.HostIdentity) {
		if _, ok := world.Get[readmeHero](shard, hero); ok {
			heroes = append(heroes, hero)
		}
	}

	require.Len(t, heroes, 1)

	ball := heroes[0]
	state := func() (readmeHero, physics2d.Transform2D, physics2d.PhysicsBody2D) {
		hero, _ := world.Get[readmeHero](shard, ball)
		pose, _ := world.Get[physics2d.Transform2D](shard, ball)
		pb, _ := world.Get[physics2d.PhysicsBody2D](shard, ball)

		return hero, pose, pb
	}

	for range 29 {
		_, err := shard.Tick(world.TickInput{})
		require.NoError(t, err)
	}

	hero, pose, pb := state()
	require.False(t, hero.Grounded, "the ball is still in the air")
	require.Zero(t, hero.Landings)
	require.Less(t, pose.Position.Y, 10.0, "and falling")
	require.InDelta(t, 0.3, pb.Shapes.At(0).Friction, 0)

	for range 211 {
		_, err := shard.Tick(world.TickInput{})
		require.NoError(t, err)
	}

	hero, pose, pb = state()
	require.InDelta(t, 0.5, pose.Position.Y, 0.02, "the ball rests on the floor, a radius above its top")
	require.True(t, hero.Grounded)
	require.Positive(t, hero.Landings, "the landing was received")
	require.InDelta(t, 0.5, hero.Surface, 0, "what it landed on is the floor's one shape")
	require.InDelta(t, 0.9, pb.Shapes.At(0).Friction, 0, "the edit of tick 30 is in the table")
}

// TestReadmeShapes checks the shapes README.md builds and the errors it quotes.
func TestReadmeShapes(t *testing.T) {
	t.Parallel()

	wedge := physics2d.ColliderShape{
		ShapeType:    physics2d.ShapeTypeConvexPolygon,
		Density:      1,
		Friction:     0.4,
		CategoryBits: readmeCatWorld,
		MaskBits:     readmeCatWorld | readmeCatPlayer,
	}.WithVertices(
		physics2d.Vec2{X: 0, Y: 0},
		physics2d.Vec2{X: 2, Y: 0},
		physics2d.Vec2{X: 1, Y: 1.5},
	)
	require.NoError(t, wedge.Validate())
	require.Len(t, wedge.PolygonVertices(), 3)

	tooMany := wedge.WithVertices(make([]physics2d.Vec2, physics2d.MaxPolygonVertices+1)...)
	require.EqualError(t, tooMany.Validate(), "vertex_count: must be between 0 and 8, got 9")
	require.Nil(t, tooMany.PolygonVertices())

	// A chain is one-sided. These points run right to left, which puts the solid side on top.
	ledge := physics2d.ColliderShape{
		ShapeType:    physics2d.ShapeTypeStaticChain,
		Friction:     0.6,
		CategoryBits: readmeCatWorld,
		MaskBits:     readmeCatWorld | readmeCatPlayer,
		ChainPoints: world.ListOf(
			physics2d.Vec2{X: 6, Y: 0},
			physics2d.Vec2{X: 2, Y: 0},
			physics2d.Vec2{X: -2, Y: 0},
			physics2d.Vec2{X: -6, Y: 0},
		),
	}
	require.NoError(t, ledge.Validate())

	ledge.ChainPoints.Delete(3, 4)
	require.EqualError(t, ledge.Validate(), "chain_points: a chain needs at least 4 points, got 3")

	// A shape with no category or no mask collides with nothing, and Validate does not object.
	ghost := physics2d.ColliderShape{ShapeType: physics2d.ShapeTypeCircle, Radius: 0.5, Density: 1}
	require.NoError(t, ghost.Validate())
	require.Zero(t, ghost.Filter().CategoryBits|ghost.Filter().MaskBits)
}
