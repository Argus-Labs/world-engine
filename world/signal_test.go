package world_test

import (
	"fmt"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/world"
	"github.com/argus-labs/world-engine/world/worldtest"
)

type sigPing struct{ N int }

type sigExt struct{ N int }

// sigTrace is a singleton the signal systems write what they saw into.
type sigTrace struct{ Lines world.List[string] }

// pingFirst receives host-injected sigExt and sends two pings.
type pingFirst struct {
	Ext   world.Recv[sigExt]
	Out   world.Send[sigPing]
	Trace world.WriteSingleton[sigTrace]
}

func (s pingFirst) Run(world.Tick) {
	s.Trace.Set(sigTrace{})

	for x := range s.Ext.All() {
		s.Trace.Mut().Lines.Append(fmt.Sprintf("first ext %d", x.N))
	}

	s.Out.Send(sigPing{N: 1})
	s.Out.Send(sigPing{N: 2})
}

// pingMiddle receives pings and sends one more of the same type.
type pingMiddle struct {
	In    world.Recv[sigPing]
	Out   world.Send[sigPing]
	Trace world.WriteSingleton[sigTrace]
}

func (s pingMiddle) Run(world.Tick) {
	record := func(when string) {
		for p := range s.In.All() {
			s.Trace.Mut().Lines.Append(fmt.Sprintf("middle %s %d", when, p.N))
		}
	}

	record("before")
	s.Out.Send(sigPing{N: 3})
	record("after")

	if s.In.Len() != 2 {
		panic("a system saw its own send")
	}
}

type pingLast struct {
	In    world.Recv[sigPing]
	Trace world.WriteSingleton[sigTrace]
}

func (s pingLast) Run(world.Tick) {
	for p := range s.In.All() {
		s.Trace.Mut().Lines.Append(fmt.Sprintf("last %d", p.N))
	}
}

func pingModule() world.ModuleDef {
	return world.Module("sig",
		world.Singleton[sigTrace](),
		world.Signal[sigPing](),
		world.Signal[sigExt](world.External),
		world.System(pingFirst{}),
		world.System(pingMiddle{}),
		world.System(pingLast{}),
	)
}

func traceLines(w *worldtest.Harness) []string {
	return slices.Collect(worldtest.GetSingleton[sigTrace](w).Lines.Values())
}

// TestSignalOrdering: a signal reaches the systems scheduled after its sender, once the sender
// has returned; a system never sees its own sends; the stream is in schedule order, then send
// order; and nothing crosses a tick.
func TestSignalOrdering(t *testing.T) {
	t.Parallel()

	w := worldtest.New(t, pingModule())
	w.Tick()

	assert.Equal(t, []string{
		"middle before 1", "middle before 2",
		"middle after 1", "middle after 2", // its own ping 3 is not there
		"last 1", "last 2", "last 3",
	}, traceLines(w))
	assert.Equal(t, []sigPing{{N: 1}, {N: 2}, {N: 3}}, worldtest.Signals[sigPing](w))

	// The same again next tick: nothing was carried over.
	w.Tick()
	assert.Len(t, traceLines(w), 7)

	// A host-injected signal is there from the start of the tick, for that tick only.
	worldtest.SendSignal(w, sigExt{N: 9})
	worldtest.SendSignal(w, sigExt{N: 8})
	w.Tick()
	assert.Equal(t, []string{"first ext 9", "first ext 8"}, traceLines(w)[:2])
	assert.Len(t, traceLines(w), 9)

	w.Tick()
	assert.Len(t, traceLines(w), 7)
}

type lonelySender struct {
	Out world.Send[sigPing]
}

func (lonelySender) Run(world.Tick) {}

type lonelyReceiver struct {
	In world.Recv[sigPing]
}

func (lonelyReceiver) Run(world.Tick) {}

type extReceiver struct {
	In world.Recv[sigExt]
}

func (extReceiver) Run(world.Tick) {}

// selfTalker sends and receives the same signal: it cannot be its own sender or its own receiver.
type selfTalker struct {
	In  world.Recv[sigPing]
	Out world.Send[sigPing]
}

func (selfTalker) Run(world.Tick) {}

// TestSignalStartupChecks: a signal that could be lost is a startup error, not a silent drop.
func TestSignalStartupChecks(t *testing.T) {
	t.Parallel()

	build := func(parts ...world.Part) error {
		_, err := world.New(world.Module("sig", parts...))
		return err
	}

	ping := world.Signal[sigPing]()
	ext := world.Signal[sigExt](world.External)

	t.Run("sent, never received", func(t *testing.T) {
		t.Parallel()

		err := build(ping, world.System(lonelySender{}))
		require.ErrorIs(t, err, world.ErrSignalNeverRead)
		require.ErrorContains(t, err, "sig.sigPing")
		require.ErrorContains(t, err, "sig.lonelySender")
	})

	t.Run("received only by an earlier system", func(t *testing.T) {
		t.Parallel()

		// The receiver runs first, so it never sees what the sender sends.
		err := build(ping, world.System(lonelyReceiver{}), world.System(lonelySender{}))
		require.ErrorIs(t, err, world.ErrSignalNeverSent)
	})

	t.Run("received, never sent", func(t *testing.T) {
		t.Parallel()

		err := build(ping, world.System(lonelyReceiver{}))
		require.ErrorIs(t, err, world.ErrSignalNeverSent)
		assert.ErrorContains(t, err, "sig.lonelyReceiver")
	})

	t.Run("a system is not its own receiver", func(t *testing.T) {
		t.Parallel()

		err := build(ping, world.System(lonelySender{}), world.System(selfTalker{}))
		require.ErrorIs(t, err, world.ErrSignalNeverRead)
		assert.ErrorContains(t, err, "sig.selfTalker")
	})

	t.Run("an External signal needs no sender", func(t *testing.T) {
		t.Parallel()

		require.NoError(t, build(ext, world.System(extReceiver{})))
	})

	t.Run("sender then receiver", func(t *testing.T) {
		t.Parallel()

		require.NoError(t, build(ping, world.System(lonelySender{}), world.System(lonelyReceiver{})))
	})

	t.Run("stages decide who is later", func(t *testing.T) {
		t.Parallel()

		// Declared receiver first, but its stage runs second.
		mod := world.Module("sig", ping,
			world.Stage("late", world.System(lonelyReceiver{})),
			world.Stage("early", world.System(lonelySender{})),
		)

		_, err := world.NewWithOptions(world.Options{Stages: []world.StageName{"early", "late"}}, mod)
		require.NoError(t, err)

		_, err = world.NewWithOptions(world.Options{Stages: []world.StageName{"late", "early"}}, mod)
		require.ErrorIs(t, err, world.ErrSignalNeverSent)
	})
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

func TestIdentityKinds(t *testing.T) {
	t.Parallel()

	player := world.PlayerIdentity("auth0|123")
	assert.Equal(t, world.Identity("p:auth0|123"), player)

	sub, ok := player.Player()
	assert.True(t, ok)
	assert.Equal(t, "auth0|123", sub)

	_, ok = player.Address()
	assert.False(t, ok)
	assert.False(t, player.IsHost())

	other := world.Address("example.lobby").Identity()
	assert.Equal(t, world.Identity("s:example.lobby"), other)

	addr, ok := other.Address()
	assert.True(t, ok)
	assert.Equal(t, world.Address("example.lobby"), addr)

	sub, ok = other.Player()
	assert.False(t, ok)
	assert.Empty(t, sub)

	assert.True(t, world.HostIdentity.IsHost())
	assert.Equal(t, world.HostIdentity, world.Identity("host"))

	group := world.GroupIdentity("team/1")
	assert.Equal(t, world.Identity("g:team/1"), group)

	name, ok := group.Group()
	assert.True(t, ok)
	assert.Equal(t, "team/1", name)

	_, ok = player.Group()
	assert.False(t, ok)

	// A player cannot name themselves into another kind: the prefix is part of the identity.
	assert.False(t, world.PlayerIdentity("host").IsHost())
	_, ok = world.PlayerIdentity("g:red").Group()
	assert.False(t, ok)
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
