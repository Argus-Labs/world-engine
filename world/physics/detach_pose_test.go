package physics_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/world"
	"github.com/argus-labs/world-engine/world/bag"
	"github.com/argus-labs/world-engine/world/physics"
)

type detachGame struct {
	bag   *bag.Bag
	poses world.SyncMap[world.ID, physics.Transform2D]
	space *physics.Space
	id    world.ID
	step  int
}

func (g *detachGame) Update(ctx *world.Context) {
	g.step++
	switch g.step {
	case 1:
		g.id = g.bag.Spawn(ctx)
		g.space.Attach(
			g.id,
			physics.Transform2D{Position: physics.Vec2{X: 3, Y: 4}},
			physics.Velocity2D{},
			physics.Body2D{
				BodyType: physics.BodyTypeDynamic,
				Active:   true,
				Awake:    true,
				Shapes: []physics.ColliderShape{{
					ShapeType: physics.ShapeTypeCircle,
					Radius:    1,
					Density:   1,
				}},
			},
		)
	case 2:
		g.space.Detach(g.id)
	}

	g.space.Step(ctx)
}

func TestDetachDeletesPublicTransformPose(t *testing.T) {
	var g *detachGame

	w, err := world.New(world.MakeFactory(func(reg *world.Registry) *detachGame {
		b := bag.New(reg)
		poses := world.NewSyncMap[world.ID, physics.Transform2D](reg, "physics.Poses")
		g = &detachGame{
			bag:   b,
			poses: poses,
			space: physics.NewSpace(reg, b, physics.WithPublicTransforms(poses)),
		}

		return g
	}))
	require.NoError(t, err)

	defer func() { _ = w.Close() }()

	_, err = w.Tick()
	require.NoError(t, err)
	require.True(t, g.poses.Has(g.id), "attached body must appear in public transforms")

	_, err = w.Tick()
	require.NoError(t, err)
	require.False(t, g.poses.Has(g.id), "detached body must be removed from public transforms")
}
