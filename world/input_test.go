package world_test

import (
	"fmt"
	"slices"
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

type policyCmd struct{ N int }

type openCmd struct{ N int }

type policySystem struct {
	Cmds world.Cmds[policyCmd]
	Open world.Cmds[openCmd]
	Ext  world.Recv[sigExt]
}

func (s policySystem) Run(world.Tick) {
	s.Cmds.Each(func(world.Cmd[policyCmd]) error { return nil })
	s.Open.Each(func(c world.Cmd[openCmd]) error {
		if c.Body.N < 0 {
			return world.Rejectf("N is %d", c.Body.N)
		}

		return nil
	})
}

// TestSenderPolicyAndReplies: every input gets one reply, in input order, and an input from a
// sender its type does not accept is refused before any system sees it.
func TestSenderPolicyAndReplies(t *testing.T) {
	t.Parallel()

	mod := world.Module("pol",
		world.Command[policyCmd](), // players only, the default
		world.Command[openCmd](world.From(world.Players|world.Shards|world.Host)),
		world.Signal[sigExt](world.External), // host only, the default
		world.Signal[sigPing](),
		world.System(lonelySender{}),
		world.System(lonelyReceiver{}),
		world.System(policySystem{}),
	)

	shard, err := world.New(mod)
	require.NoError(t, err)

	player, other := world.PlayerIdentity("alice"), world.Address("proj.other").Identity()

	inputs := []world.Input{
		{Sender: player, Seq: 10, Body: policyCmd{}},
		{Sender: other, Seq: 11, Body: policyCmd{}},
		{Sender: world.HostIdentity, Seq: 12, Body: policyCmd{}},
		{Sender: "nobody", Seq: 13, Body: policyCmd{}},
		{Sender: other, Seq: 14, Body: openCmd{}},
		{Sender: world.HostIdentity, Seq: 15, Body: openCmd{N: -4}},
		{Sender: world.HostIdentity, Seq: 16, Body: sigExt{}},
		{Sender: player, Seq: 17, Body: sigExt{}},
		{Sender: world.HostIdentity, Seq: 18, Body: sigPing{}}, // not External: not an input
		{Sender: player, Seq: 19, Body: 42},
		{Sender: player, Seq: 20, Body: nil},
	}

	res, err := shard.Tick(inputs...)
	require.NoError(t, err)
	require.Len(t, res.Replies, len(inputs))

	want := []world.ReplyCode{
		world.CodeOK, world.CodeForbidden, world.CodeForbidden, world.CodeForbidden,
		world.CodeOK, world.CodeRejected,
		world.CodeOK, world.CodeForbidden,
		world.CodeUnknown, world.CodeUnknown, world.CodeUnknown,
	}

	for i, reply := range res.Replies {
		assert.Equal(t, want[i], reply.Code, "input %d", i)
		assert.Equal(t, inputs[i].Seq, reply.Seq)
		assert.Equal(t, inputs[i].Sender, reply.Sender)
	}

	assert.Equal(t, "N is -4", res.Replies[5].Message)
	require.ErrorIs(t, res.Replies[1].Err, world.ErrSenderNotAllowed)
	require.ErrorIs(t, res.Replies[9].Err, world.ErrUnknownInput)

	// The schema says who may send what.
	from := map[string]world.Senders{}
	for _, entry := range shard.Schema() {
		from[entry.Name] = entry.From
	}

	assert.Equal(t, world.Players, from["pol.policyCmd"])
	assert.Equal(t, world.Players|world.Shards|world.Host, from["pol.openCmd"])
	assert.Equal(t, world.Host, from["pol.sigExt"])
	assert.Zero(t, from["pol.sigPing"])
}

// TestTickSystemTakesAnySignalFromTheHost: in a tick that runs one system alone, the host may
// stand in for the systems that did not run and hand it a signal that is not External. Nobody
// else may, and a whole tick still refuses one.
func TestTickSystemTakesAnySignalFromTheHost(t *testing.T) {
	t.Parallel()

	shard, err := world.New(pingModule())
	require.NoError(t, err)

	var nilPing *sigPing

	inputs := []world.Input{
		{Sender: world.HostIdentity, Seq: 1, Body: sigPing{N: 7}},
		{Sender: world.HostIdentity, Seq: 2, Body: &sigPing{N: 8}},
		{Sender: world.PlayerIdentity("alice"), Seq: 3, Body: sigPing{N: 9}},
		{Sender: world.HostIdentity, Seq: 4, Body: nilPing},
		{Sender: world.HostIdentity, Seq: 5, Body: 42},
	}

	res, err := shard.TickSystem("sig.pingLast", inputs...)
	require.NoError(t, err)

	codes := make([]world.ReplyCode, 0, len(res.Replies))
	for _, reply := range res.Replies {
		codes = append(codes, reply.Code)
	}

	assert.Equal(t, []world.ReplyCode{
		world.CodeOK, world.CodeOK, world.CodeUnknown, world.CodeUnknown, world.CodeUnknown,
	}, codes)

	trace, ok := world.GetSingleton[sigTrace](shard)
	require.True(t, ok)
	assert.Equal(t, []string{"last 7", "last 8"}, slices.Collect(trace.Lines.Values()))

	res, err = shard.Tick(inputs[:1]...)
	require.NoError(t, err)
	assert.Equal(t, world.CodeUnknown, res.Replies[0].Code, "a whole tick takes External signals only")
}

type nilRejCmd struct{}

type nilRejSystem struct {
	Cmds world.Cmds[nilRejCmd]
}

func (s nilRejSystem) Run(world.Tick) {
	s.Cmds.Each(func(world.Cmd[nilRejCmd]) error {
		var rej *world.RejectionError
		return rej
	})
}

// TestTypedNilRejectionError checks that a typed-nil *RejectionError is neither reported as a
// rejection by IsRejection nor turned into CodeRejected by Tick.
func TestTypedNilRejectionError(t *testing.T) {
	t.Parallel()

	var nilRej *world.RejectionError

	assert.False(t, world.IsRejection(nilRej))
	assert.False(t, world.IsRejection(fmt.Errorf("wrapped: %w", nilRej)))
	assert.True(t, world.IsRejection(world.Reject("nope")))
	assert.True(t, world.IsRejection(fmt.Errorf("wrapped: %w", world.Reject("nope"))))

	shard, err := world.New(world.Module("nr",
		world.Command[nilRejCmd](),
		world.System(nilRejSystem{}),
	))
	require.NoError(t, err)

	res, err := shard.Tick(world.Input{
		Sender: world.PlayerIdentity("alice"),
		Seq:    1,
		Body:   nilRejCmd{},
	})
	require.NoError(t, err)
	require.Len(t, res.Replies, 1)
	assert.Equal(t, world.CodeInternal, res.Replies[0].Code)
	assert.False(t, world.IsRejection(res.Replies[0].Err))
}
