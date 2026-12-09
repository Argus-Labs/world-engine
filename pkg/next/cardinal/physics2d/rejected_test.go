package physics2d_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/pkg/next/cardinal"
	physics "github.com/argus-labs/world-engine/pkg/next/cardinal/physics2d"
)

// moveCmd moves a body along x and asks the physics world what is at its new place. It is
// rejected when Reject is set.
type moveCmd struct {
	Target cardinal.Entity
	X      float64
	Reject bool
}

// probeCmd asks the physics world what is at X.
type probeCmd struct {
	X      float64
	AtRest bool
}

// probeSeen is what the probes found: whether a ray down through x hit something, at the place a
// move went to and at the place the body rests.
type probeSeen struct {
	HitAtMove bool
	HitAtRest bool
}

// mover handles both commands, before the step.
type mover struct {
	Moves      cardinal.Cmds[moveCmd]
	Probes     cardinal.Cmds[probeCmd]
	Transforms cardinal.Write[physics.Transform2D]
	Seen       cardinal.WriteSingleton[probeSeen]
	Physics    physics.Query
}

func rayDown(x float64) physics.RaycastRequest {
	return physics.RaycastRequest{Origin: physics.Vec2{X: x, Y: 5}, End: physics.Vec2{X: x, Y: -5}}
}

func (s mover) Run(cardinal.Tick) {
	s.Moves.Each(func(cmd cardinal.Cmd[moveCmd]) error {
		tr, _ := s.Transforms.Get(cmd.Body.Target)
		tr.Position.X = cmd.Body.X
		s.Transforms.Set(cmd.Body.Target, tr)
		s.Physics.Raycast(rayDown(cmd.Body.X))

		if cmd.Body.Reject {
			return cardinal.Reject("not there")
		}

		return nil
	})

	s.Probes.Each(func(cmd cardinal.Cmd[probeCmd]) error {
		hit := s.Physics.Raycast(rayDown(cmd.Body.X)).Hit

		seen := s.Seen.Mut()
		if cmd.Body.AtRest {
			seen.HitAtRest = hit
		} else {
			seen.HitAtMove = hit
		}

		return nil
	})
}

// TestRejectedCommandLeavesNoBodyBehind: on the tick after the shard dropped the Box2D world, the
// first query builds a new one from the tables as they are at that moment. When that query runs
// inside a command that is then rejected, the world it built holds the command's writes, which the
// rejection undoes. The shard drops that world with them: the next query does not find the body
// where the rejected command put it, the step does not wake the sleeping body to move it back, and
// the shard ends the tick in the state of a twin that never got the command.
func TestRejectedCommandLeavesNoBodyBehind(t *testing.T) {
	t.Parallel()

	const (
		stageGame    cardinal.StageName = "game"
		stagePhysics cardinal.StageName = "physics"
	)

	newShard := func(t *testing.T) (*cardinal.Shard, cardinal.Entity) {
		t.Helper()

		shard, err := cardinal.NewShard(
			cardinal.ShardOptions{TickRate: 20, Stages: []cardinal.StageName{stageGame, stagePhysics}},
			cardinal.Module("probe",
				cardinal.Command[moveCmd](),
				cardinal.Command[probeCmd](),
				cardinal.Singleton[probeSeen](),
				cardinal.Stage(stageGame, cardinal.System[mover]()),
			),
			physics.Module(physics.Config{Stage: stagePhysics}),
		)
		require.NoError(t, err)

		sleeper := body(physics.BodyTypeDynamic, circle(0.5))
		sleeper.Awake = false

		e, err := shard.Spawn(cardinal.HostIdentity, physics.Transform2D{}, physics.Velocity2D{}, sleeper)
		require.NoError(t, err)

		// The first tick builds the world, with the body asleep at the origin.
		_, err = shard.Tick(cardinal.TickInput{})
		require.NoError(t, err)

		return shard, e
	}

	player := cardinal.PlayerIdentity("p")

	for _, drop := range []struct {
		name string
		drop func(t *testing.T, shard *cardinal.Shard)
	}{
		{"kept", func(*testing.T, *cardinal.Shard) {}},
		{"invalidated", func(_ *testing.T, shard *cardinal.Shard) { shard.InvalidateResources() }},
		{"restored", func(t *testing.T, shard *cardinal.Shard) {
			same, _ := newShard(t)
			require.NoError(t, shard.Load(same.View()))
		}},
	} {
		t.Run(drop.name, func(t *testing.T) {
			t.Parallel()

			shard, e := newShard(t)
			twin, twinE := newShard(t)
			require.Equal(t, e, twinE)

			drop.drop(t, shard)
			drop.drop(t, twin)

			probes := []cardinal.Input{
				{Sender: player, Seq: 2, Body: probeCmd{X: 10}},
				{Sender: player, Seq: 3, Body: probeCmd{X: 0, AtRest: true}},
			}

			res, err := shard.Tick(cardinal.TickInput{Inputs: append([]cardinal.Input{
				{Sender: player, Seq: 1, Body: moveCmd{Target: e, X: 10, Reject: true}},
			}, probes...)})
			require.NoError(t, err)
			require.Equal(t, cardinal.CodeRejected, res.Replies[0].Code)

			_, err = twin.Tick(cardinal.TickInput{Inputs: probes})
			require.NoError(t, err)

			seen, _ := cardinal.GetSingleton[probeSeen](shard)
			assert.False(t, seen.HitAtMove, "a probe found the body where the rejected command put it")
			assert.True(t, seen.HitAtRest, "a probe did not find the body where it rests")

			tr, _ := cardinal.Get[physics.Transform2D](shard, e)
			pb, _ := cardinal.Get[physics.PhysicsBody2D](shard, e)

			assert.Zero(t, tr.Position.X)
			assert.False(t, pb.Awake, "the step woke the sleeping body")
			assert.Equal(t, twin.Digest(), shard.Digest(), "the rejected command left a trace")

			for range 3 {
				_, err = shard.Tick(cardinal.TickInput{})
				require.NoError(t, err)
				_, err = twin.Tick(cardinal.TickInput{})
				require.NoError(t, err)
			}

			pb, _ = cardinal.Get[physics.PhysicsBody2D](shard, e)
			assert.False(t, pb.Awake, "the sleeping body woke later")
			assert.Equal(t, twin.Digest(), shard.Digest(), "the shard and its twin went apart")
		})
	}
}
