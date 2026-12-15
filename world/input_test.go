package world_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/world"
)

type inCmd struct{ N int64 }

type inSig struct{ N int64 }

// inSeen is what inSystem received: sums, so recording it allocates nothing.
type inSeen struct {
	Cmds, CmdSum int64
	Sigs, SigSum int64
}

type inSystem struct {
	Cmds world.Cmds[inCmd]
	Sigs world.Recv[inSig]
	Seen world.WriteSingleton[inSeen]
}

func (s inSystem) Run(world.Tick) {
	seen := s.Seen.Mut()

	for sig := range s.Sigs.All() {
		seen.Sigs++
		seen.SigSum += sig.N
	}

	s.Cmds.Each(func(c world.Cmd[inCmd]) error {
		seen.Cmds++
		seen.CmdSum += c.Body.N

		return nil
	})
}

func inputShard(t *testing.T) *world.World {
	t.Helper()

	shard, err := world.New(world.Module("in",
		world.Singleton[inSeen](),
		world.Command[inCmd](),
		world.Signal[inSig](world.External),
		world.System(inSystem{}),
	))
	require.NoError(t, err)

	return shard
}

// TestPointerInputBodies: an input's body may be a pointer to a registered type. The shard reads
// what it points to when Tick takes it and never again, so a host can keep its inputs in a pool
// and hand out the same memory tick after tick without converting a struct to an interface, which
// allocates. A nil pointer is an unknown input, not a crash.
func TestPointerInputBodies(t *testing.T) {
	t.Parallel()

	shard := inputShard(t)
	alice, host := world.PlayerIdentity("alice"), world.HostIdentity
	red := world.GroupIdentity("red")

	cmd, sig := &inCmd{N: 2}, &inSig{N: 4}
	twice := &cmd

	res, err := shard.Tick([]world.Input{
		{Sender: alice, Seq: 0, Body: inCmd{N: 1}},
		{Sender: alice, Seq: 1, Body: cmd},
		{Sender: host, Seq: 2, Body: inSig{N: 3}},
		{Sender: host, Seq: 3, Body: sig},
		{Sender: alice, Seq: 4, Body: (*inCmd)(nil)},
		{Sender: host, Seq: 5, Body: (*inSig)(nil)},
		{Sender: host, Seq: 6, Body: cmd},        // a command from the host: the sender rule holds
		{Sender: alice, Seq: 7, Body: sig},       // an external signal from a player
		{Sender: alice, Seq: 8, Body: twice},     // a pointer to a pointer is no registered type
		{Sender: alice, Seq: 9, Body: &inSeen{}}, // nor is a pointer to a type that is not an input
		{Sender: red, Seq: 10, Body: cmd},        // a group matches no sender policy
	}...)
	require.NoError(t, err)

	codes := make([]world.ReplyCode, len(res.Replies))
	for i, reply := range res.Replies {
		codes[i] = reply.Code
	}

	assert.Equal(t, []world.ReplyCode{
		world.CodeOK, world.CodeOK, world.CodeOK, world.CodeOK,
		world.CodeUnknown, world.CodeUnknown,
		world.CodeForbidden, world.CodeForbidden,
		world.CodeUnknown, world.CodeUnknown,
		world.CodeForbidden,
	}, codes)
	require.ErrorIs(t, res.Replies[4].Err, world.ErrUnknownInput)
	assert.Contains(t, res.Replies[4].Message, "nil")
	require.ErrorIs(t, res.Replies[5].Err, world.ErrUnknownInput)

	seen, _ := world.GetSingleton[inSeen](shard)
	assert.Equal(t, inSeen{Cmds: 2, CmdSum: 3, Sigs: 2, SigSum: 7}, seen)

	// The memory is the sender's again: writing to it changes nothing the shard holds, and the
	// next tick reads what it holds then.
	digest := shard.Digest()
	cmd.N, sig.N = 100, 200

	require.Equal(t, digest, shard.RecomputeDigest())

	_, err = shard.Tick([]world.Input{
		{Sender: alice, Body: cmd}, {Sender: host, Body: sig},
	}...)
	require.NoError(t, err)

	seen, _ = world.GetSingleton[inSeen](shard)
	assert.Equal(t, inSeen{Cmds: 3, CmdSum: 103, Sigs: 3, SigSum: 207}, seen)
}

// TestPooledInputsDoNotAllocate: a tick fed from pooled pointer bodies allocates nothing, on the
// host's side or the shard's.
func TestPooledInputsDoNotAllocate(t *testing.T) {
	if raceEnabled {
		t.Skip("the race detector changes what escapes to the heap")
	}

	shard := inputShard(t)
	alice, host := world.PlayerIdentity("alice"), world.HostIdentity

	cmds, sigs := make([]inCmd, 16), make([]inSig, 16)
	inputs := make([]world.Input, 0, 32)

	for i := range cmds {
		inputs = append(inputs,
			world.Input{Sender: alice, Seq: uint64(2 * i), Body: &cmds[i]},
			world.Input{Sender: host, Seq: uint64(2*i + 1), Body: &sigs[i]},
		)
	}

	round := int64(0)
	tick := func() {
		round++

		for i := range cmds {
			cmds[i].N, sigs[i].N = round, -round
		}

		if _, err := shard.Tick(inputs...); err != nil {
			t.Fatal(err)
		}
	}

	for range 4 {
		tick()
	}

	require.Zero(t, testing.AllocsPerRun(100, tick))

	seen, _ := world.GetSingleton[inSeen](shard)
	assert.Equal(t, seen.Cmds, seen.Sigs)
	assert.Equal(t, seen.CmdSum, -seen.SigSum)
	assert.Positive(t, seen.CmdSum)
}
