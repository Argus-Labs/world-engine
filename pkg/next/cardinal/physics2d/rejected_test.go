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

// askCmd asks the physics world what is below X. The asker rejects it, and it writes nothing.
type askCmd struct {
	X float64
}

// asker handles askCmd before the step. Like a handler that keeps a tally, it can write a
// singleton; it writes none. It notes in builds how many worlds the module had built when it
// started, which is every build before this tick's.
type asker struct {
	Asks    cardinal.Cmds[askCmd]
	Seen    cardinal.WriteSingleton[probeSeen]
	Physics physics.Query
	builds  *int
}

func (s asker) Run(cardinal.Tick) {
	*s.builds = physics.Builds(s.Physics)

	s.Asks.Each(func(cmd cardinal.Cmd[askCmd]) error {
		s.Physics.Raycast(rayDown(cmd.Body.X))

		return cardinal.Reject("only asking")
	})
}

// newAskShard is a shard with n sleeping circles 2 m apart along x and the asker before the step,
// after the tick that built its first world. builds is what the asker last noted.
func newAskShard(tb testing.TB, n int) (*cardinal.Shard, *int) {
	tb.Helper()

	const (
		stageGame    cardinal.StageName = "game"
		stagePhysics cardinal.StageName = "physics"
	)

	builds := new(int)

	shard, err := cardinal.NewShard(
		cardinal.ShardOptions{TickRate: 20, Stages: []cardinal.StageName{stageGame, stagePhysics}},
		cardinal.Module("ask",
			cardinal.Command[askCmd](),
			cardinal.Singleton[probeSeen](),
			cardinal.Stage(stageGame, cardinal.System(asker{builds: builds})),
		),
		physics.Module(physics.Config{Stage: stagePhysics}),
	)
	require.NoError(tb, err)

	for i := range n {
		sleeper := body(physics.BodyTypeDynamic, circle(0.5))
		sleeper.Awake = false

		_, err = shard.Spawn(cardinal.HostIdentity,
			physics.Transform2D{Position: physics.Vec2{X: 2 * float64(i)}}, physics.Velocity2D{}, sleeper)
		require.NoError(tb, err)
	}

	_, err = shard.Tick(cardinal.TickInput{})
	require.NoError(tb, err)

	return shard, builds
}

// asks is n inputs of askCmd from one player, numbered from seq.
func asks(n int, seq uint64) []cardinal.Input {
	inputs := make([]cardinal.Input, n)
	for i := range inputs {
		inputs[i] = cardinal.Input{
			Sender: cardinal.PlayerIdentity("p"), Seq: seq + uint64(i), Body: askCmd{X: 2 * float64(i%10)},
		}
	}

	return inputs
}

// TestRejectedQueriesRebuildAfterAnInvalidation: on the tick after the shard dropped the Box2D
// world, the first query builds a new one. The shard drops it with the command it ran in when
// that command is rejected, though the command wrote nothing, so each rejected command's query
// builds the world again, and so does the step: 51 worlds on the tick of 50 such commands. That
// is the cost of a rejected command leaving no trace (Argus-Labs/world-engine#1257).
// The shard ends the tick as a twin that got no command.
func TestRejectedQueriesRebuildAfterAnInvalidation(t *testing.T) {
	t.Parallel()

	shard, builds := newAskShard(t, 20)
	twin, _ := newAskShard(t, 20)

	shard.InvalidateResources()
	twin.InvalidateResources()

	res, err := shard.Tick(cardinal.TickInput{Inputs: asks(50, 1)})
	require.NoError(t, err)
	require.Len(t, res.Replies, 50)

	for _, reply := range res.Replies {
		require.Equal(t, cardinal.CodeRejected, reply.Code)
	}

	_, err = twin.Tick(cardinal.TickInput{})
	require.NoError(t, err)
	assert.Equal(t, twin.Digest(), shard.Digest(), "a rejected command that only asked left a trace")

	// The next tick's asker sees what the last one built: the first world, and 51 more.
	_, err = shard.Tick(cardinal.TickInput{})
	require.NoError(t, err)
	assert.Equal(t, 52, *builds, "a rejected command kept the world its query built")
}

// BenchmarkRejectedQueriesAfterInvalidation: 3000 sleeping bodies and 200 rejected commands that
// each make one query, on a tick after the shard dropped the Box2D world, as it does on every tick
// it snapshots. Each command's query builds the world (Argus-Labs/world-engine#1257). One
// operation is the invalidation and that tick.
func BenchmarkRejectedQueriesAfterInvalidation(b *testing.B) {
	shard, builds := newAskShard(b, 3000)
	b.Cleanup(shard.InvalidateResources)

	// A tick for the asker to note the first world.
	if _, err := shard.Tick(cardinal.TickInput{}); err != nil {
		b.Fatal(err)
	}

	seq := uint64(1)
	before := *builds

	b.ResetTimer()

	for range b.N {
		shard.InvalidateResources()

		if _, err := shard.Tick(cardinal.TickInput{Inputs: asks(200, seq)}); err != nil {
			b.Fatal(err)
		}

		seq += 200
	}

	b.StopTimer()

	if _, err := shard.Tick(cardinal.TickInput{}); err != nil {
		b.Fatal(err)
	}

	b.ReportMetric(float64(*builds-before)/float64(b.N), "builds/op")
}

// heldWrite is how a heldWriteCmd writes.
type heldWrite int

const (
	// putBackThroughPointer moves the body to x = 10 through the pointer the system took before
	// its commands, queries there, and moves the body back.
	putBackThroughPointer heldWrite = iota
	// putBackThroughSet does the same through Set, on the row the system already holds.
	putBackThroughSet
	// leftThroughPointer moves the body through the pointer, queries there, and leaves it.
	leftThroughPointer
	// velocityDeleted deletes the body's velocity, a write the shard logs, and queries at x = 10.
	velocityDeleted
)

// heldWriteCmd writes Target as Via says and is rejected.
type heldWriteCmd struct {
	Target cardinal.Entity
	Via    heldWrite
}

// heldWriter takes the target's transform through Mut before its commands, as a system that tends
// a row on every tick does, and keeps the pointer. Then it handles heldWriteCmd and probeCmd,
// before the step.
type heldWriter struct {
	Writes     cardinal.Cmds[heldWriteCmd]
	Probes     cardinal.Cmds[probeCmd]
	Transforms cardinal.Write[physics.Transform2D]
	Velocities cardinal.Write[physics.Velocity2D]
	Seen       cardinal.WriteSingleton[probeSeen]
	Physics    physics.Query
	target     *cardinal.Entity
}

func (s heldWriter) Run(cardinal.Tick) {
	held := s.Transforms.Mut(*s.target)

	s.Writes.Each(func(cmd cardinal.Cmd[heldWriteCmd]) error {
		switch cmd.Body.Via {
		case putBackThroughPointer:
			held.Position.X = 10

			s.Physics.Raycast(rayDown(10))

			held.Position.X = 0
		case putBackThroughSet:
			tr := *held
			tr.Position.X = 10
			s.Transforms.Set(cmd.Body.Target, tr)
			s.Physics.Raycast(rayDown(10))

			tr.Position.X = 0
			s.Transforms.Set(cmd.Body.Target, tr)
		case leftThroughPointer:
			held.Position.X = 10

			s.Physics.Raycast(rayDown(10))
		case velocityDeleted:
			s.Velocities.Delete(cmd.Body.Target)
			s.Physics.Raycast(rayDown(10))
		}

		return cardinal.Reject("not there")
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

// newHeldWriteShard is a shard with one body asleep at the origin and the held writer before the
// step, after the tick that built its first world.
func newHeldWriteShard(t *testing.T) (*cardinal.Shard, cardinal.Entity) {
	t.Helper()

	const (
		stageGame    cardinal.StageName = "game"
		stagePhysics cardinal.StageName = "physics"
	)

	target := new(cardinal.Entity)

	shard, err := cardinal.NewShard(
		cardinal.ShardOptions{TickRate: 20, Stages: []cardinal.StageName{stageGame, stagePhysics}},
		cardinal.Module("held",
			cardinal.Command[heldWriteCmd](),
			cardinal.Command[probeCmd](),
			cardinal.Singleton[probeSeen](),
			cardinal.Stage(stageGame, cardinal.System(heldWriter{target: target})),
		),
		physics.Module(physics.Config{Stage: stagePhysics}),
	)
	require.NoError(t, err)

	sleeper := body(physics.BodyTypeDynamic, circle(0.5))
	sleeper.Awake = false

	*target, err = shard.Spawn(cardinal.HostIdentity, physics.Transform2D{}, physics.Velocity2D{}, sleeper)
	require.NoError(t, err)

	_, err = shard.Tick(cardinal.TickInput{})
	require.NoError(t, err)

	return shard, *target
}

var heldWrites = []struct {
	name string
	via  heldWrite
}{
	{"put back through the pointer", putBackThroughPointer},
	{"put back through Set", putBackThroughSet},
	{"left through the pointer", leftThroughPointer},
	{"velocity deleted", velocityDeleted},
}

// TestRejectedWriteToAHeldRowLeavesNoBodyBehind: a system that took a row through Mut before its
// commands can write it again with no call the shard logs. When a rejected command does, and a
// query inside it builds the world on the tick after the shard dropped it, the shard still drops
// that world with the command, even if the command put the value back before it ended. The
// probes after it see the body where it rests, the step does not wake it, and the shard ends the
// tick, and the three after it, in the state of a twin that never got the command.
func TestRejectedWriteToAHeldRowLeavesNoBodyBehind(t *testing.T) {
	t.Parallel()

	player := cardinal.PlayerIdentity("p")

	for _, write := range heldWrites {
		t.Run(write.name, func(t *testing.T) {
			t.Parallel()

			shard, e := newHeldWriteShard(t)
			twin, _ := newHeldWriteShard(t)

			shard.InvalidateResources()
			twin.InvalidateResources()

			probes := []cardinal.Input{
				{Sender: player, Seq: 2, Body: probeCmd{X: 10}},
				{Sender: player, Seq: 3, Body: probeCmd{X: 0, AtRest: true}},
			}

			res, err := shard.Tick(cardinal.TickInput{Inputs: append([]cardinal.Input{
				{Sender: player, Seq: 1, Body: heldWriteCmd{Target: e, Via: write.via}},
			}, probes...)})
			require.NoError(t, err)
			require.Equal(t, cardinal.CodeRejected, res.Replies[0].Code)

			_, err = twin.Tick(cardinal.TickInput{Inputs: probes})
			require.NoError(t, err)

			seen, _ := cardinal.GetSingleton[probeSeen](shard)
			assert.False(t, seen.HitAtMove, "a probe found the body where the rejected command put it")
			assert.True(t, seen.HitAtRest, "a probe did not find the body where it rests")

			pb, _ := cardinal.Get[physics.PhysicsBody2D](shard, e)
			assert.False(t, pb.Awake, "the step woke the sleeping body")
			assert.Equal(t, twin.Digest(), shard.Digest(), "the rejected command left a trace")

			for range 3 {
				_, err = shard.Tick(cardinal.TickInput{})
				require.NoError(t, err)
				_, err = twin.Tick(cardinal.TickInput{})
				require.NoError(t, err)
			}

			assert.Equal(t, twin.Digest(), shard.Digest(), "the shard and its twin went apart")
		})
	}
}

// TestRejectedWriteToAHeldRowLeavesNoTrace: as above with no probe after the command, so only the
// step uses the world the command built. The shard ends the tick, and the three after it, in the
// state of a twin that never got the command.
func TestRejectedWriteToAHeldRowLeavesNoTrace(t *testing.T) {
	t.Parallel()

	player := cardinal.PlayerIdentity("p")

	for _, write := range heldWrites[:2] {
		t.Run(write.name, func(t *testing.T) {
			t.Parallel()

			shard, e := newHeldWriteShard(t)
			twin, _ := newHeldWriteShard(t)

			shard.InvalidateResources()
			twin.InvalidateResources()

			res, err := shard.Tick(cardinal.TickInput{Inputs: []cardinal.Input{
				{Sender: player, Seq: 1, Body: heldWriteCmd{Target: e, Via: write.via}},
			}})
			require.NoError(t, err)
			require.Equal(t, cardinal.CodeRejected, res.Replies[0].Code)

			_, err = twin.Tick(cardinal.TickInput{})
			require.NoError(t, err)

			pb, _ := cardinal.Get[physics.PhysicsBody2D](shard, e)
			assert.False(t, pb.Awake, "the step woke the sleeping body")
			assert.Equal(t, twin.Digest(), shard.Digest(), "the rejected command left a trace")

			for range 3 {
				_, err = shard.Tick(cardinal.TickInput{})
				require.NoError(t, err)
				_, err = twin.Tick(cardinal.TickInput{})
				require.NoError(t, err)
			}

			assert.Equal(t, twin.Digest(), shard.Digest(), "the shard and its twin went apart")
		})
	}
}

// pileQueryCmd asks the physics world what is below X, and is rejected.
type pileQueryCmd struct {
	X float64
}

// pileWriteQueryCmd moves Target to X, Y, asks what is below X, and is rejected.
type pileWriteQueryCmd struct {
	Target cardinal.Entity
	X, Y   float64
}

// pileMoveCmd moves Target to X, Y.
type pileMoveCmd struct {
	Target cardinal.Entity
	X, Y   float64
}

// pileSpawnCmd spawns a dynamic box at X, Y.
type pileSpawnCmd struct {
	X, Y float64
}

// piler handles the pile commands before the step: the rejected ones first, then the moves and
// the spawns, which are accepted.
type piler struct {
	Queries      cardinal.Cmds[pileQueryCmd]
	WriteQueries cardinal.Cmds[pileWriteQueryCmd]
	Moves        cardinal.Cmds[pileMoveCmd]
	Spawns       cardinal.Cmds[pileSpawnCmd]
	Ents         cardinal.Entities
	Transforms   cardinal.Write[physics.Transform2D]
	Velocities   cardinal.Write[physics.Velocity2D]
	Bodies       cardinal.Write[physics.PhysicsBody2D]
	Physics      physics.Query
}

func (s piler) Run(cardinal.Tick) {
	s.Queries.Each(func(cmd cardinal.Cmd[pileQueryCmd]) error {
		s.Physics.Raycast(rayDown(cmd.Body.X))

		return cardinal.Reject("only asking")
	})

	s.WriteQueries.Each(func(cmd cardinal.Cmd[pileWriteQueryCmd]) error {
		tr, _ := s.Transforms.Get(cmd.Body.Target)
		tr.Position = physics.Vec2{X: cmd.Body.X, Y: cmd.Body.Y}
		s.Transforms.Set(cmd.Body.Target, tr)
		s.Physics.Raycast(rayDown(cmd.Body.X))

		return cardinal.Reject("not there")
	})

	s.Moves.Each(func(cmd cardinal.Cmd[pileMoveCmd]) error {
		tr, _ := s.Transforms.Get(cmd.Body.Target)
		tr.Position = physics.Vec2{X: cmd.Body.X, Y: cmd.Body.Y}
		s.Transforms.Set(cmd.Body.Target, tr)

		return nil
	})

	s.Spawns.Each(func(cmd cardinal.Cmd[pileSpawnCmd]) error {
		e := s.Ents.Spawn(cardinal.HostIdentity)
		s.Transforms.Set(e, physics.Transform2D{Position: physics.Vec2{X: cmd.Body.X, Y: cmd.Body.Y}})
		s.Velocities.Set(e, physics.Velocity2D{})
		s.Bodies.Set(e, body(physics.BodyTypeDynamic, box(0.5, 0.5)))

		return nil
	})
}

// newPileShard is a shard under gravity with a box far away in the lowest entity slot, the ground,
// and a pile of twelve boxes on it, three ticks in. It returns the entities in that order.
func newPileShard(t *testing.T) (*cardinal.Shard, []cardinal.Entity) {
	t.Helper()

	const (
		stageGame    cardinal.StageName = "game"
		stagePhysics cardinal.StageName = "physics"
	)

	shard, err := cardinal.NewShard(
		cardinal.ShardOptions{TickRate: 20, Stages: []cardinal.StageName{stageGame, stagePhysics}},
		cardinal.Module("pile",
			cardinal.Command[pileQueryCmd](),
			cardinal.Command[pileWriteQueryCmd](),
			cardinal.Command[pileMoveCmd](),
			cardinal.Command[pileSpawnCmd](),
			cardinal.Stage(stageGame, cardinal.System[piler]()),
		),
		physics.Module(physics.Config{Stage: stagePhysics, Gravity: physics.Vec2{Y: -10}}),
	)
	require.NoError(t, err)

	far, err := shard.Spawn(cardinal.HostIdentity, physics.Transform2D{Position: physics.Vec2{X: 50, Y: 50}},
		physics.Velocity2D{}, body(physics.BodyTypeDynamic, box(0.5, 0.5)))
	require.NoError(t, err)

	floor, err := shard.Spawn(cardinal.HostIdentity, physics.Transform2D{Position: physics.Vec2{Y: -1}},
		physics.Velocity2D{}, ground(20))
	require.NoError(t, err)

	ents := []cardinal.Entity{far, floor}

	for row := range 4 {
		for col := range 3 {
			e, err := shard.Spawn(cardinal.HostIdentity,
				physics.Transform2D{Position: physics.Vec2{X: float64(col)*1.02 - 1, Y: 0.5 + float64(row)*1.02}},
				physics.Velocity2D{}, body(physics.BodyTypeDynamic, box(0.5, 0.5)))
			require.NoError(t, err)

			ents = append(ents, e)
		}
	}

	for range 3 {
		_, err = shard.Tick(cardinal.TickInput{})
		require.NoError(t, err)
	}

	return shard, ents
}

// requireTwinFor120Ticks fails at the first of the next 120 ticks on which shard and twin differ.
func requireTwinFor120Ticks(t *testing.T, shard, twin *cardinal.Shard) {
	t.Helper()

	for i := range 120 {
		require.Equal(t, twin.Digest(), shard.Digest(), "the shard and its twin went apart %d ticks later", i)

		_, err := shard.Tick(cardinal.TickInput{})
		require.NoError(t, err)
		_, err = twin.Tick(cardinal.TickInput{})
		require.NoError(t, err)
	}
}

// TestRejectedQueryLeavesNoTraceForLaterWrites: on the tick after the shard dropped the Box2D
// world, a rejected command's query builds a new one though the command wrote nothing. If the
// shard kept that world, the tick's later accepted writes would reach Box2D through the step's
// sync, where a twin that never got the command builds its world at the step from the final
// tables, and the two run apart: a box moved into the pile lands differently, and a box spawned
// into a recycled low slot is a different body. The shard drops the world with the command, and
// stays the twin's for 120 ticks.
func TestRejectedQueryLeavesNoTraceForLaterWrites(t *testing.T) {
	t.Parallel()

	player := cardinal.PlayerIdentity("p")

	for _, c := range []struct {
		name     string
		freeSlot bool
		input    func(ents []cardinal.Entity) cardinal.Input
	}{
		{"a box moved into the pile", false, func(ents []cardinal.Entity) cardinal.Input {
			return cardinal.Input{Sender: player, Seq: 2, Body: pileMoveCmd{Target: ents[len(ents)-1], X: 0.2, Y: 5}}
		}},
		{"a box spawned into the pile", false, func([]cardinal.Entity) cardinal.Input {
			return cardinal.Input{Sender: player, Seq: 2, Body: pileSpawnCmd{X: 0.3, Y: 5}}
		}},
		{"a box spawned into a recycled low slot", true, func([]cardinal.Entity) cardinal.Input {
			return cardinal.Input{Sender: player, Seq: 2, Body: pileSpawnCmd{X: 0.3, Y: 5}}
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()

			shard, ents := newPileShard(t)
			twin, _ := newPileShard(t)

			if c.freeSlot {
				for _, s := range []*cardinal.Shard{shard, twin} {
					s.Destroy(ents[0])

					_, err := s.Tick(cardinal.TickInput{})
					require.NoError(t, err)
				}
			}

			require.Equal(t, twin.Digest(), shard.Digest())

			shard.InvalidateResources()
			twin.InvalidateResources()

			write := c.input(ents)

			res, err := shard.Tick(cardinal.TickInput{Inputs: []cardinal.Input{
				{Sender: player, Seq: 1, Body: pileQueryCmd{X: 0}}, write,
			}})
			require.NoError(t, err)
			require.Equal(t, cardinal.CodeRejected, res.Replies[0].Code)

			_, err = twin.Tick(cardinal.TickInput{Inputs: []cardinal.Input{write}})
			require.NoError(t, err)

			requireTwinFor120Ticks(t, shard, twin)
		})
	}
}

// TestRejectedWriteAndQueryLeaveNoTrace: a rejected command moves a box of the pile and asks the
// physics world about it, on an ordinary tick, where the world was built before the command, and
// on the tick after the shard dropped it, where the query builds it. Either way the shard stays
// the twin's, which never got the command, for 120 ticks.
func TestRejectedWriteAndQueryLeaveNoTrace(t *testing.T) {
	t.Parallel()

	player := cardinal.PlayerIdentity("p")

	for _, invalidate := range []bool{false, true} {
		name := map[bool]string{false: "on an ordinary tick", true: "on the tick after an invalidation"}[invalidate]

		t.Run(name, func(t *testing.T) {
			t.Parallel()

			shard, ents := newPileShard(t)
			twin, _ := newPileShard(t)
			require.Equal(t, twin.Digest(), shard.Digest())

			if invalidate {
				shard.InvalidateResources()
				twin.InvalidateResources()
			}

			res, err := shard.Tick(cardinal.TickInput{Inputs: []cardinal.Input{
				{Sender: player, Seq: 1, Body: pileWriteQueryCmd{Target: ents[len(ents)-1], X: 0.2, Y: 0.6}},
			}})
			require.NoError(t, err)
			require.Equal(t, cardinal.CodeRejected, res.Replies[0].Code)

			_, err = twin.Tick(cardinal.TickInput{})
			require.NoError(t, err)

			requireTwinFor120Ticks(t, shard, twin)
		})
	}
}
