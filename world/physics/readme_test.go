package physics_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/world"
	"github.com/argus-labs/world-engine/world/physics"
)

// The code of README.md, compiled and run. Keep the two in step: a name here is the README's
// with "readme" in front.

const (
	readmeCatWorld  uint64 = 1 << 0
	readmeCatPlayer uint64 = 1 << 1
)

type readmeHero struct {
	Grounded bool
	Landings int
	Surface  float64
}

type readmeMatch struct {
	Physics *physics.Space
	Heroes  world.Table[readmeHero]
}

func readmeNewMatch(reg *world.Registry) *readmeMatch {
	return &readmeMatch{
		Physics: physics.NewSpace(reg, physics.WithGravity(physics.Vec2{Y: -10}), physics.WithPublicMotion()),
		Heroes:  world.NewTable[readmeHero](reg, "game.Hero"),
	}
}

func (m *readmeMatch) Update(ctx *world.Context) {
	contacts := m.Physics.Step(ctx)
	m.land(contacts)
	m.checkGround()
}

func (m *readmeMatch) Init(ctx *world.Context) {
	// A dynamic circle.
	ball := ctx.Entities.Spawn(world.HostIdentity)
	m.Heroes.Set(ball, readmeHero{})
	m.Physics.Attach(ball, physics.Transform2D{Position: physics.Vec2{X: 0, Y: 10}}, physics.Velocity2D{},
		physics.NewBody2D(physics.BodyTypeDynamic, physics.ColliderShape{
			ShapeType:    physics.ShapeTypeCircle,
			Radius:       0.5,
			Density:      1,
			Friction:     0.3,
			Restitution:  0.2,
			CategoryBits: readmeCatPlayer,
			MaskBits:     readmeCatWorld,
		}))

	// A static box: world geometry. Its top is at y = 0.
	floor := ctx.Entities.Spawn(world.HostIdentity)
	m.Physics.Attach(floor, physics.Transform2D{Position: physics.Vec2{X: 0, Y: -1}}, physics.Velocity2D{},
		physics.NewBody2D(physics.BodyTypeStatic, physics.ColliderShape{
			ShapeType:    physics.ShapeTypeBox,
			HalfExtents:  physics.Vec2{X: 25, Y: 1},
			Friction:     0.5,
			CategoryBits: readmeCatWorld,
			MaskBits:     readmeCatWorld | readmeCatPlayer,
		}))
}

func (m *readmeMatch) grip(hero world.Entity) {
	m.Physics.Bodies.Mut(hero).Shapes[0].Friction = 0.9
}

var readmeWedge = physics.ColliderShape{
	ShapeType:    physics.ShapeTypeConvexPolygon,
	Density:      1,
	Friction:     0.4,
	CategoryBits: readmeCatWorld,
	MaskBits:     readmeCatWorld | readmeCatPlayer,
}.WithVertices(
	physics.Vec2{X: 0, Y: 0},
	physics.Vec2{X: 2, Y: 0},
	physics.Vec2{X: 1, Y: 1.5},
)

var readmeLedge = physics.ColliderShape{
	ShapeType:    physics.ShapeTypeStaticChain,
	Friction:     0.6,
	CategoryBits: readmeCatWorld,
	MaskBits:     readmeCatWorld | readmeCatPlayer,
	ChainPoints: []physics.Vec2{
		{X: 6, Y: 0},
		{X: 2, Y: 0},
		{X: -2, Y: 0},
		{X: -6, Y: 0},
	},
}

func (m *readmeMatch) checkGround() {
	// What a shape of category catPlayer would collide with among the catWorld shapes: the
	// hero's own circle is not one of them, so the ray does not hit it.
	ground := physics.QueryFilter{CategoryBits: readmeCatPlayer, MaskBits: readmeCatWorld}

	for hero := range m.Heroes.All() {
		at, _ := m.Physics.Transforms.Get(hero)
		below := physics.Vec2{X: at.Position.X, Y: at.Position.Y - 0.6}

		hit := m.Physics.Raycast(physics.RaycastRequest{Origin: at.Position, End: below, Filter: &ground})
		m.Heroes.Mut(hero).Grounded = hit.Hit
	}
}

func (m *readmeMatch) land(contacts physics.Contacts) {
	for _, hit := range contacts.Begin {
		// A is the lower entity of the two, whichever moved: look at both ends.
		m.landed(hit.EntityA, hit.EntityB, hit.ShapeB)
		m.landed(hit.EntityB, hit.EntityA, hit.ShapeA)
	}
}

// landed records, if e is a hero, the shape of the other body it ran into.
func (m *readmeMatch) landed(e, other world.Entity, shape int) {
	hero := m.Heroes.Mut(e)
	if hero == nil {
		return
	}

	if pb, ok := m.Physics.Bodies.Get(other); ok {
		hero.Landings++
		hero.Surface = pb.Shapes[shape].Friction
	}
}

// TestReadme runs the README's match: the ball falls onto the floor, bounces on its surface of
// friction 0.5, ends up grounded half a metre above it, and a grip changes its shape.
func TestReadme(t *testing.T) {
	t.Parallel()

	w, err := world.New(world.MakeFactory(readmeNewMatch), world.Options{TickRate: 60})
	require.NoError(t, err)

	for range 240 {
		_, err = w.Tick()
		require.NoError(t, err)
	}

	m, ok := w.Game().(*readmeMatch)
	require.True(t, ok)

	ball, hero, ok := m.Heroes.FirstOwnedBy(world.HostIdentity)
	require.True(t, ok)
	assert.GreaterOrEqual(t, hero.Landings, 1)
	assert.InDelta(t, 0.5, hero.Surface, 0)
	assert.True(t, hero.Grounded)

	at, _ := m.Physics.Transforms.Get(ball)
	assert.InDelta(t, 0.5, at.Position.Y, 0.02)

	require.NoError(t, w.Do(func(*world.Context) { m.grip(ball) }))

	pb, _ := m.Physics.Bodies.Get(ball)
	assert.InDelta(t, 0.9, pb.Shapes[0].Friction, 0)
}

// TestReadmeShapes checks what the README says of its shapes.
func TestReadmeShapes(t *testing.T) {
	t.Parallel()

	require.NoError(t, readmeWedge.Validate())
	assert.Len(t, readmeWedge.PolygonVertices(), 3)
	require.NoError(t, readmeLedge.Validate())

	tooMany := make([]physics.Vec2, physics.MaxPolygonVertices+1)
	require.EqualError(
		t,
		readmeWedge.WithVertices(tooMany...).Validate(),
		"vertex_count: must be between 0 and 8, got 9",
	)

	short := readmeLedge
	short.ChainPoints = short.ChainPoints[:3]
	require.EqualError(t, short.Validate(), "chain_points: a chain needs at least 4 points, got 3")

	assert.False(t, physics.Body2D{}.Active, "a struct literal is inactive")
	assert.True(t, physics.NewBody2D(physics.BodyTypeDynamic).Active)
}
