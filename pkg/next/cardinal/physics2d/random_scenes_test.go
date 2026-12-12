package physics2d_test

import (
	"fmt"
	"math/rand/v2"
	"os"
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/pkg/next/cardinal"
	physics "github.com/argus-labs/world-engine/pkg/next/cardinal/physics2d"
	"github.com/argus-labs/world-engine/pkg/testutils"
)

// Seeded random scenes: each seed builds a scene of random valid bodies over a thick static
// floor, simulates it, and checks that
//   - every generated body passes Validate and is simulated;
//   - no solid dynamic body tunnels through the static floor;
//   - the final state digest is the same in two serial runs and in one parallel run (Workers: 4).
//
// The harness adds a fourth check on every tick of every run: its two shards agree.

const (
	randomSceneSeeds  = 6
	randomSceneBodies = 40
	randomSceneTicks  = 300
	floorTop          = 0.0
	floorHalfHeight   = 5.0
	floorHalfWidth    = 250.0
	floorCategory     = uint64(1)
	sceneSeedEnv      = "PHYSICS2D_SCENE_SEED"
)

type bodySpec struct {
	label             string
	pb                physics.PhysicsBody2D
	x, y, vx, vy      float64
	solidAgainstFloor bool
}

func genScene(r *rand.Rand, n int) []bodySpec {
	specBodyTypes := miscBodyTypes()
	specShapes := []physics.ShapeType{
		physics.ShapeTypeCircle, physics.ShapeTypeBox, physics.ShapeTypeConvexPolygon,
		physics.ShapeTypeCapsule,
	}
	specLineShapes := []physics.ShapeType{
		physics.ShapeTypeEdge, physics.ShapeTypeStaticChain, physics.ShapeTypeStaticChainLoop,
	}

	specs := make([]bodySpec, 0, n)
	for i := range n {
		kind := specBodyTypes[r.IntN(len(specBodyTypes))]

		shapes := specShapes
		if kind != physics.BodyTypeDynamic {
			shapes = append(append([]physics.ShapeType(nil), specShapes...), specLineShapes...)
		}

		shape := sampleShape(shapes[r.IntN(len(shapes))])
		shape.Density = 0.5 + r.Float64()*4
		shape.Friction = r.Float64()
		shape.Restitution = r.Float64() * 0.8
		shape.IsSensor = r.IntN(6) == 0
		shape.CategoryBits = 1 << r.IntN(64)

		shape.MaskBits = r.Uint64()
		if r.IntN(2) == 0 {
			shape.MaskBits |= floorCategory
		}

		// Kinematic bodies have infinite mass and could legitimately squeeze a dynamic body through
		// the floor; keep them non-colliding so the floor invariant holds cleanly.
		if kind == physics.BodyTypeKinematic {
			shape.MaskBits = 0
		}

		shape.GroupIndex = int32(r.IntN(5) - 2)

		pb := physics.NewPhysicsBody2D(kind, shape)
		pb.Active = r.IntN(10) != 0
		pb.Awake = r.IntN(4) != 0
		pb.SleepingAllowed = r.IntN(4) != 0
		pb.Bullet = r.IntN(3) == 0
		pb.FixedRotation = r.IntN(3) == 0
		pb.GravityScale = r.Float64()*3 - 1
		pb.LinearDamping = r.Float64() * 2
		pb.AngularDamping = r.Float64() * 2

		s := bodySpec{
			label: fmt.Sprintf("b%02d_%s_%s", i, miscKindName(kind), miscShapeName(shape.ShapeType)),
			pb:    pb,
			x:     r.Float64()*80 - 40,
			y:     3 + r.Float64()*27,
		}
		if kind == physics.BodyTypeDynamic || kind == physics.BodyTypeKinematic {
			s.vx = r.Float64()*40 - 20
			s.vy = r.Float64()*40 - 20
		}

		s.solidAgainstFloor = kind == physics.BodyTypeDynamic && pb.Active && !shape.IsSensor &&
			shape.MaskBits&floorCategory != 0
		specs = append(specs, s)
	}

	return specs
}

// runRandomScene simulates a scene and returns how many bodies it held and the final digest of
// the shard's state.
func runRandomScene(t *testing.T, specs []bodySpec, workers int) (int, uint64) {
	t.Helper()

	h := newWorld(t, withWorkers(workers))

	floor := physics.NewPhysicsBody2D(physics.BodyTypeStatic, physics.ColliderShape{
		ShapeType:    physics.ShapeTypeBox,
		HalfExtents:  vec(floorHalfWidth, floorHalfHeight),
		Friction:     0.5,
		CategoryBits: floorCategory,
		MaskBits:     ^uint64(0),
	})
	h.spawn("floor", 0, floorTop-floorHalfHeight, floor)

	ids := make([]cardinal.Entity, len(specs))
	for i, s := range specs {
		require.NoError(t, s.pb.Validate(), "the generator makes valid bodies only: %s", s.label)

		ids[i] = h.spawnFull(s.label,
			physics.Transform2D{Position: vec(s.x, s.y)},
			physics.Velocity2D{Linear: vec(s.vx, s.vy)},
			s.pb)
	}

	h.tickN(randomSceneTicks)

	// The digest is taken before any query: a query is a tick of its own, and the tick number is
	// state.
	digest := h.w.Digest()

	for i, s := range specs {
		if !s.solidAgainstFloor {
			continue
		}

		pos := h.pos(ids[i])
		assert.GreaterOrEqual(t, pos.Y, floorTop-1.5,
			"solid dynamic body %s tunneled through floor (spawn=(%.2f,%.2f) v=(%.2f,%.2f) end=(%.2f,%.2f))",
			s.label, s.x, s.y, s.vx, s.vy, pos.X, pos.Y)
	}

	tracked := miscTracked(h)
	assert.Equal(t, [2]int{len(specs) + 1, len(specs) + 1}, tracked, "every valid body of the scene is simulated")

	return tracked[1], digest
}

func randomSceneSeedList(t *testing.T) []uint64 {
	t.Helper()

	if pinned := os.Getenv(sceneSeedEnv); pinned != "" {
		seed, err := strconv.ParseUint(pinned, 16, 64)
		require.NoError(t, err, "%s must be a hex scene seed", sceneSeedEnv)

		return []uint64{seed}
	}

	root := testutils.NewRand(t)
	seeds := make([]uint64, randomSceneSeeds)

	for i := range seeds {
		seeds[i] = root.Uint64()
	}

	return seeds
}

func TestRandomScenes(t *testing.T) {
	t.Parallel()

	for _, seed := range randomSceneSeedList(t) {
		t.Run(fmt.Sprintf("seed_%016x", seed), func(t *testing.T) {
			t.Parallel()

			specs := genScene(rand.New(rand.NewPCG(seed, seed^0x9e3779b97f4a7c15)), randomSceneBodies)

			n0, h0 := runRandomScene(t, specs, 0)
			n0b, h0b := runRandomScene(t, specs, 0)
			n4, h4 := runRandomScene(t, specs, 4)

			require.Equal(t, n0, n0b)
			require.Equal(t, h0, h0b,
				"same seed simulated twice differed; reproduce with %s=%016x", sceneSeedEnv, seed)
			require.Equal(t, n0, n4)
			require.Equal(t, h0, h4,
				"worker count changed result; reproduce with %s=%016x", sceneSeedEnv, seed)
		})
	}
}
