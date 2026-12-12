package physics2d_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/pkg/next/cardinal"
	physics "github.com/argus-labs/world-engine/pkg/next/cardinal/physics2d"
)

// registerEarlyListener receives a contact signal. Listed before the physics module it runs
// before the step, where no contact signal can reach it.
type registerEarlyListener struct {
	Begin cardinal.Recv[physics.ContactBegin]
}

func (registerEarlyListener) Run(cardinal.Tick) {}

// registerDropBall spawns a ball in a bare shard and returns it.
func registerDropBall(t *testing.T, shard *cardinal.Shard) cardinal.Entity {
	t.Helper()

	ball, err := shard.Spawn(cardinal.HostIdentity,
		physics.Transform2D{Position: vec(0, 5)}, physics.Velocity2D{}, body(physics.BodyTypeDynamic, circle(0.5)))
	require.NoError(t, err)

	return ball
}

func registerTickN(t *testing.T, shard *cardinal.Shard, n int) {
	t.Helper()

	for range n {
		_, err := shard.Tick(cardinal.TickInput{})
		require.NoError(t, err)
	}
}

func registerBallY(t *testing.T, shard *cardinal.Shard, ball cardinal.Entity) float64 {
	t.Helper()

	tr, ok := cardinal.Get[physics.Transform2D](shard, ball)
	require.True(t, ok)

	return tr.Position.Y
}

// TestRegister_RejectedShardLeavesModuleDefUsable verifies that a shard refusing the module, here
// because another module already declared one of its components, leaves the ModuleDef usable: a
// fresh shard accepts it and simulates.
func TestRegister_RejectedShardLeavesModuleDefUsable(t *testing.T) {
	t.Parallel()

	def := physics.Module(physics.Config{Gravity: vec(0, -10)})

	_, err := cardinal.NewShard(cardinal.ShardOptions{TickRate: tickRate},
		cardinal.Module("clash", cardinal.Component[physics.Transform2D]()), def)
	require.ErrorIs(t, err, cardinal.ErrDuplicateType)
	require.ErrorContains(t, err, "physics2d.Transform2D")

	fresh, err := cardinal.NewShard(cardinal.ShardOptions{TickRate: tickRate}, def)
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

	_, err := cardinal.NewShard(cardinal.ShardOptions{}, def, def)
	require.ErrorIs(t, err, cardinal.ErrDuplicateModule)
	require.ErrorContains(t, err, physics.ModuleName)

	_, err = cardinal.NewShard(cardinal.ShardOptions{}, def, physics.Module(physics.Config{Gravity: vec(0, -10)}))
	require.ErrorIs(t, err, cardinal.ErrDuplicateModule)
}

// TestRegister_OneModuleDefServesTwoShards verifies that a ModuleDef holds no simulation state of
// its own: two shards built from it step independently, and compute the same thing.
func TestRegister_OneModuleDefServesTwoShards(t *testing.T) {
	t.Parallel()

	def := physics.Module(physics.Config{Gravity: vec(0, -10)})

	first, err := cardinal.NewShard(cardinal.ShardOptions{TickRate: tickRate}, def)
	require.NoError(t, err)

	second, err := cardinal.NewShard(cardinal.ShardOptions{TickRate: tickRate}, def)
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

	const sim cardinal.StageName = "sim"

	staged := cardinal.ShardOptions{TickRate: tickRate, Stages: []cardinal.StageName{"input", sim}}

	_, err := cardinal.NewShard(staged, physics.Module(physics.Config{}))
	require.ErrorIs(t, err, cardinal.ErrUnstagedSystem, "a shard with stages needs Config.Stage")

	_, err = cardinal.NewShard(cardinal.ShardOptions{TickRate: tickRate}, physics.Module(physics.Config{Stage: sim}))
	require.ErrorIs(t, err, cardinal.ErrUnknownStage, "Config.Stage must be one of the shard's stages")

	shard, err := cardinal.NewShard(staged, physics.Module(physics.Config{Gravity: vec(0, -10), Stage: sim}))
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
	listener := cardinal.Module("listener", cardinal.System[registerEarlyListener]())

	_, err := cardinal.NewShard(cardinal.ShardOptions{}, listener, def)
	require.ErrorIs(t, err, cardinal.ErrSignalNeverSent)

	_, err = cardinal.NewShard(cardinal.ShardOptions{}, def, listener)
	require.NoError(t, err, "the same listener after the step is accepted")
}
