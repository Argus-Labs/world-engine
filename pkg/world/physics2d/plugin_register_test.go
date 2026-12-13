package physics2d_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/pkg/world"
	physics "github.com/argus-labs/world-engine/pkg/world/physics2d"
)

// registerEarlyListener receives a contact signal. Listed before the physics module it runs
// before the step, where no contact signal can reach it.
type registerEarlyListener struct {
	Begin world.Recv[physics.ContactBegin]
}

func (registerEarlyListener) Run(world.Tick) {}

// registerDropBall spawns a ball in a bare shard and returns it.
func registerDropBall(t *testing.T, shard *world.World) world.Entity {
	t.Helper()

	ball, err := shard.Spawn(world.HostIdentity,
		physics.Transform2D{Position: vec(0, 5)}, physics.Velocity2D{}, body(physics.BodyTypeDynamic, circle(0.5)))
	require.NoError(t, err)

	return ball
}

func registerTickN(t *testing.T, shard *world.World, n int) {
	t.Helper()

	for range n {
		_, err := shard.Tick(world.TickInput{})
		require.NoError(t, err)
	}
}

func registerBallY(t *testing.T, shard *world.World, ball world.Entity) float64 {
	t.Helper()

	tr, ok := world.Get[physics.Transform2D](shard, ball)
	require.True(t, ok)

	return tr.Position.Y
}

// TestRegister_RejectedShardLeavesModuleDefUsable verifies that a shard refusing the module, here
// because another module already declared one of its components, leaves the ModuleDef usable: a
// fresh shard accepts it and simulates.
func TestRegister_RejectedShardLeavesModuleDefUsable(t *testing.T) {
	t.Parallel()

	def := physics.Module(physics.Config{Gravity: vec(0, -10)})

	_, err := world.NewWithOptions(world.Options{TickRate: tickRate},
		world.Module("clash", world.Component[physics.Transform2D]()), def)
	require.ErrorIs(t, err, world.ErrDuplicateType)
	require.ErrorContains(t, err, "physics2d.Transform2D")

	fresh, err := world.NewWithOptions(world.Options{TickRate: tickRate}, def)
	require.NoError(t, err)

	ball := registerDropBall(t, fresh)
	registerTickN(t, fresh, 1)
	assert.Less(t, registerBallY(t, fresh, ball), 5.0, "the module must be live on the shard that accepted it")
}

// TestRegister_DuplicateModuleFailsCleanly verifies that a shard cannot hold the module twice,
// whether from one ModuleDef or from two.
func TestRegister_DuplicateModuleFailsCleanly(t *testing.T) {
	t.Parallel()

	def := physics.Module(physics.Config{})

	_, err := world.NewWithOptions(world.Options{}, def, def)
	require.ErrorIs(t, err, world.ErrDuplicateModule)
	require.ErrorContains(t, err, physics.ModuleName)

	_, err = world.NewWithOptions(world.Options{}, def, physics.Module(physics.Config{Gravity: vec(0, -10)}))
	require.ErrorIs(t, err, world.ErrDuplicateModule)
}

// TestRegister_OneModuleDefServesTwoShards verifies that a ModuleDef holds no simulation state of
// its own: two shards built from it step independently, and compute the same thing.
func TestRegister_OneModuleDefServesTwoShards(t *testing.T) {
	t.Parallel()

	def := physics.Module(physics.Config{Gravity: vec(0, -10)})

	first, err := world.NewWithOptions(world.Options{TickRate: tickRate}, def)
	require.NoError(t, err)

	second, err := world.NewWithOptions(world.Options{TickRate: tickRate}, def)
	require.NoError(t, err)

	ballFirst := registerDropBall(t, first)
	ballSecond := registerDropBall(t, second)
	require.Equal(t, ballFirst, ballSecond, "two shards built alike hand out the same entity")

	registerTickN(t, first, 30)
	assert.Less(t, registerBallY(t, first, ballFirst), 4.0, "the first shard's ball falls")
	assert.InDelta(t, 5.0, registerBallY(t, second, ballSecond), 0,
		"the second shard's ball must not move while only the first shard ticks")

	registerTickN(t, second, 30)
	assert.Equal(t, first.Digest(), second.Digest(), "the second shard then computes what the first did")
}

// TestRegister_StageConfig verifies where the step may stand: in the stage Config names when the
// shard declares stages, and nowhere else.
func TestRegister_StageConfig(t *testing.T) {
	t.Parallel()

	const sim world.StageName = "sim"

	staged := world.Options{TickRate: tickRate, Stages: []world.StageName{"input", sim}}

	_, err := world.NewWithOptions(staged, physics.Module(physics.Config{}))
	require.ErrorIs(t, err, world.ErrUnstagedSystem, "a shard with stages needs Config.Stage")

	_, err = world.NewWithOptions(world.Options{TickRate: tickRate}, physics.Module(physics.Config{Stage: sim}))
	require.ErrorIs(t, err, world.ErrUnknownStage, "Config.Stage must be one of the shard's stages")

	shard, err := world.NewWithOptions(staged, physics.Module(physics.Config{Gravity: vec(0, -10), Stage: sim}))
	require.NoError(t, err)

	for _, sys := range shard.Schedule() {
		if sys.Module == physics.ModuleName {
			assert.Equal(t, sim, sys.Stage, "%s runs in the configured stage", sys.Name)
		}
	}

	ball := registerDropBall(t, shard)
	registerTickN(t, shard, 1)
	assert.Less(t, registerBallY(t, shard, ball), 5.0, "the staged step simulates")
}

// TestRegister_ContactListenerBeforeTheStepIsRefused verifies the placement rule of the package
// documentation: a system that receives a contact signal has to be scheduled after the step.
func TestRegister_ContactListenerBeforeTheStepIsRefused(t *testing.T) {
	t.Parallel()

	def := physics.Module(physics.Config{})
	listener := world.Module("listener", world.System[registerEarlyListener]())

	_, err := world.NewWithOptions(world.Options{}, listener, def)
	require.ErrorIs(t, err, world.ErrSignalNeverSent)

	_, err = world.NewWithOptions(world.Options{}, def, listener)
	require.NoError(t, err, "the same listener after the step is accepted")
}
