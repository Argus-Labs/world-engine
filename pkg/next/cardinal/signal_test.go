package cardinal_test

import (
	"fmt"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/pkg/next/cardinal"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/cardinaltest"
)

type sigPing struct{ N int }

type sigExt struct{ N int }

// sigTrace is a singleton the signal systems write what they saw into.
type sigTrace struct{ Lines cardinal.List[string] }

// pingFirst receives host-injected sigExt and sends two pings.
type pingFirst struct {
	Ext   cardinal.Recv[sigExt]
	Out   cardinal.Send[sigPing]
	Trace cardinal.WriteSingleton[sigTrace]
}

func (s pingFirst) Run(cardinal.Tick) {
	s.Trace.Set(sigTrace{})

	for x := range s.Ext.All() {
		s.Trace.Mut().Lines.Append(fmt.Sprintf("first ext %d", x.N))
	}

	s.Out.Send(sigPing{N: 1})
	s.Out.Send(sigPing{N: 2})
}

// pingMiddle receives pings and sends one more of the same type.
type pingMiddle struct {
	In    cardinal.Recv[sigPing]
	Out   cardinal.Send[sigPing]
	Trace cardinal.WriteSingleton[sigTrace]
}

func (s pingMiddle) Run(cardinal.Tick) {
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
	In    cardinal.Recv[sigPing]
	Trace cardinal.WriteSingleton[sigTrace]
}

func (s pingLast) Run(cardinal.Tick) {
	for p := range s.In.All() {
		s.Trace.Mut().Lines.Append(fmt.Sprintf("last %d", p.N))
	}
}

func pingModule() cardinal.ModuleDef {
	return cardinal.Module("sig",
		cardinal.Singleton[sigTrace](),
		cardinal.Signal[sigPing](),
		cardinal.Signal[sigExt](cardinal.External),
		cardinal.System[pingFirst](),
		cardinal.System[pingMiddle](),
		cardinal.System[pingLast](),
	)
}

func traceLines(w *cardinaltest.World) []string {
	return slices.Collect(cardinaltest.GetSingleton[sigTrace](w).Lines.Values())
}

// TestSignalOrdering: a signal reaches the systems scheduled after its sender, once the sender
// has returned; a system never sees its own sends; the stream is in schedule order, then send
// order; and nothing crosses a tick.
func TestSignalOrdering(t *testing.T) {
	t.Parallel()

	w := cardinaltest.New(t, pingModule())
	w.Tick()

	assert.Equal(t, []string{
		"middle before 1", "middle before 2",
		"middle after 1", "middle after 2", // its own ping 3 is not there
		"last 1", "last 2", "last 3",
	}, traceLines(w))
	assert.Equal(t, []sigPing{{N: 1}, {N: 2}, {N: 3}}, cardinaltest.Signals[sigPing](w))

	// The same again next tick: nothing was carried over.
	w.Tick()
	assert.Len(t, traceLines(w), 7)

	// A host-injected signal is there from the start of the tick, for that tick only.
	cardinaltest.SendSignal(w, sigExt{N: 9})
	cardinaltest.SendSignal(w, sigExt{N: 8})
	w.Tick()
	assert.Equal(t, []string{"first ext 9", "first ext 8"}, traceLines(w)[:2])
	assert.Len(t, traceLines(w), 9)

	w.Tick()
	assert.Len(t, traceLines(w), 7)
}

type lonelySender struct {
	Out cardinal.Send[sigPing]
}

func (lonelySender) Run(cardinal.Tick) {}

type lonelyReceiver struct {
	In cardinal.Recv[sigPing]
}

func (lonelyReceiver) Run(cardinal.Tick) {}

type extReceiver struct {
	In cardinal.Recv[sigExt]
}

func (extReceiver) Run(cardinal.Tick) {}

// selfTalker sends and receives the same signal: it cannot be its own sender or its own receiver.
type selfTalker struct {
	In  cardinal.Recv[sigPing]
	Out cardinal.Send[sigPing]
}

func (selfTalker) Run(cardinal.Tick) {}

// TestSignalStartupChecks: a signal that could be lost is a startup error, not a silent drop.
func TestSignalStartupChecks(t *testing.T) {
	t.Parallel()

	build := func(parts ...cardinal.Part) error {
		_, err := cardinal.NewShard(cardinal.ShardOptions{}, cardinal.Module("sig", parts...))
		return err
	}

	ping := cardinal.Signal[sigPing]()
	ext := cardinal.Signal[sigExt](cardinal.External)

	t.Run("sent, never received", func(t *testing.T) {
		t.Parallel()

		err := build(ping, cardinal.System[lonelySender]())
		require.ErrorIs(t, err, cardinal.ErrSignalNeverRead)
		require.ErrorContains(t, err, "sig.sigPing")
		require.ErrorContains(t, err, "sig.lonelySender")
	})

	t.Run("received only by an earlier system", func(t *testing.T) {
		t.Parallel()

		// The receiver runs first, so it never sees what the sender sends.
		err := build(ping, cardinal.System[lonelyReceiver](), cardinal.System[lonelySender]())
		require.ErrorIs(t, err, cardinal.ErrSignalNeverSent)
	})

	t.Run("received, never sent", func(t *testing.T) {
		t.Parallel()

		err := build(ping, cardinal.System[lonelyReceiver]())
		require.ErrorIs(t, err, cardinal.ErrSignalNeverSent)
		assert.ErrorContains(t, err, "sig.lonelyReceiver")
	})

	t.Run("a system is not its own receiver", func(t *testing.T) {
		t.Parallel()

		err := build(ping, cardinal.System[lonelySender](), cardinal.System[selfTalker]())
		require.ErrorIs(t, err, cardinal.ErrSignalNeverRead)
		assert.ErrorContains(t, err, "sig.selfTalker")
	})

	t.Run("an External signal needs no sender", func(t *testing.T) {
		t.Parallel()

		require.NoError(t, build(ext, cardinal.System[extReceiver]()))
	})

	t.Run("sender then receiver", func(t *testing.T) {
		t.Parallel()

		require.NoError(t, build(ping, cardinal.System[lonelySender](), cardinal.System[lonelyReceiver]()))
	})

	t.Run("stages decide who is later", func(t *testing.T) {
		t.Parallel()

		// Declared receiver first, but its stage runs second.
		mod := cardinal.Module("sig", ping,
			cardinal.Stage("late", cardinal.System[lonelyReceiver]()),
			cardinal.Stage("early", cardinal.System[lonelySender]()),
		)

		_, err := cardinal.NewShard(cardinal.ShardOptions{Stages: []cardinal.StageName{"early", "late"}}, mod)
		require.NoError(t, err)

		_, err = cardinal.NewShard(cardinal.ShardOptions{Stages: []cardinal.StageName{"late", "early"}}, mod)
		require.ErrorIs(t, err, cardinal.ErrSignalNeverSent)
	})
}

type policyCmd struct{ N int }

type openCmd struct{ N int }

type policySystem struct {
	Cmds cardinal.Cmds[policyCmd]
	Open cardinal.Cmds[openCmd]
	Ext  cardinal.Recv[sigExt]
}

func (s policySystem) Run(cardinal.Tick) {
	s.Cmds.Each(func(cardinal.Cmd[policyCmd]) error { return nil })
	s.Open.Each(func(c cardinal.Cmd[openCmd]) error {
		if c.Body.N < 0 {
			return cardinal.Rejectf("N is %d", c.Body.N)
		}

		return nil
	})
}

// TestSenderPolicyAndReplies: every input gets one reply, in input order, and an input from a
// sender its type does not accept is refused before any system sees it.
func TestSenderPolicyAndReplies(t *testing.T) {
	t.Parallel()

	mod := cardinal.Module("pol",
		cardinal.Command[policyCmd](), // players only, the default
		cardinal.Command[openCmd](cardinal.From(cardinal.Players|cardinal.Shards|cardinal.Host)),
		cardinal.Signal[sigExt](cardinal.External), // host only, the default
		cardinal.Signal[sigPing](),
		cardinal.System[lonelySender](),
		cardinal.System[lonelyReceiver](),
		cardinal.System[policySystem](),
	)

	shard, err := cardinal.NewShard(cardinal.ShardOptions{}, mod)
	require.NoError(t, err)

	player, other := cardinal.PlayerIdentity("alice"), cardinal.ShardIdentity("proj.other")

	inputs := []cardinal.Input{
		{Sender: player, Seq: 10, Body: policyCmd{}},
		{Sender: other, Seq: 11, Body: policyCmd{}},
		{Sender: cardinal.HostIdentity, Seq: 12, Body: policyCmd{}},
		{Sender: "nobody", Seq: 13, Body: policyCmd{}},
		{Sender: other, Seq: 14, Body: openCmd{}},
		{Sender: cardinal.HostIdentity, Seq: 15, Body: openCmd{N: -4}},
		{Sender: cardinal.HostIdentity, Seq: 16, Body: sigExt{}},
		{Sender: player, Seq: 17, Body: sigExt{}},
		{Sender: cardinal.HostIdentity, Seq: 18, Body: sigPing{}}, // not External: not an input
		{Sender: player, Seq: 19, Body: 42},
		{Sender: player, Seq: 20, Body: nil},
	}

	res, err := shard.Tick(cardinal.TickInput{Inputs: inputs})
	require.NoError(t, err)
	require.Len(t, res.Replies, len(inputs))

	want := []cardinal.ReplyCode{
		cardinal.CodeOK, cardinal.CodeForbidden, cardinal.CodeForbidden, cardinal.CodeForbidden,
		cardinal.CodeOK, cardinal.CodeRejected,
		cardinal.CodeOK, cardinal.CodeForbidden,
		cardinal.CodeUnknown, cardinal.CodeUnknown, cardinal.CodeUnknown,
	}

	for i, reply := range res.Replies {
		assert.Equal(t, want[i], reply.Code, "input %d", i)
		assert.Equal(t, inputs[i].Seq, reply.Seq)
		assert.Equal(t, inputs[i].Sender, reply.Sender)
	}

	assert.Equal(t, "N is -4", res.Replies[5].Message)
	require.ErrorIs(t, res.Replies[1].Err, cardinal.ErrSenderNotAllowed)
	require.ErrorIs(t, res.Replies[9].Err, cardinal.ErrUnknownInput)

	// The schema says who may send what.
	from := map[string]cardinal.Senders{}
	for _, entry := range shard.Schema() {
		from[entry.Name] = entry.From
	}

	assert.Equal(t, cardinal.Players, from["pol.policyCmd"])
	assert.Equal(t, cardinal.Players|cardinal.Shards|cardinal.Host, from["pol.openCmd"])
	assert.Equal(t, cardinal.Host, from["pol.sigExt"])
	assert.Zero(t, from["pol.sigPing"])
}

func TestIdentityKinds(t *testing.T) {
	t.Parallel()

	player := cardinal.PlayerIdentity("auth0|123")
	assert.Equal(t, cardinal.Identity("p:auth0|123"), player)

	sub, ok := player.Player()
	assert.True(t, ok)
	assert.Equal(t, "auth0|123", sub)

	_, ok = player.Shard()
	assert.False(t, ok)
	assert.False(t, player.IsHost())

	other := cardinal.ShardIdentity("rampage.lobby")
	assert.Equal(t, cardinal.Identity("s:rampage.lobby"), other)

	addr, ok := other.Shard()
	assert.True(t, ok)
	assert.Equal(t, "rampage.lobby", addr)

	sub, ok = other.Player()
	assert.False(t, ok)
	assert.Empty(t, sub)

	assert.True(t, cardinal.HostIdentity.IsHost())
	assert.Equal(t, cardinal.HostIdentity, cardinal.Identity("host"))

	// A player cannot name themselves into another kind: the prefix is part of the identity.
	assert.False(t, cardinal.PlayerIdentity("host").IsHost())
}

// TestTickSystemTakesAnySignalFromTheHost: in a tick that runs one system alone, the host may
// stand in for the systems that did not run and hand it a signal that is not External. Nobody
// else may, and a whole tick still refuses one.
func TestTickSystemTakesAnySignalFromTheHost(t *testing.T) {
	t.Parallel()

	shard, err := cardinal.NewShard(cardinal.ShardOptions{}, pingModule())
	require.NoError(t, err)

	var nilPing *sigPing

	inputs := []cardinal.Input{
		{Sender: cardinal.HostIdentity, Seq: 1, Body: sigPing{N: 7}},
		{Sender: cardinal.HostIdentity, Seq: 2, Body: &sigPing{N: 8}},
		{Sender: cardinal.PlayerIdentity("alice"), Seq: 3, Body: sigPing{N: 9}},
		{Sender: cardinal.HostIdentity, Seq: 4, Body: nilPing},
		{Sender: cardinal.HostIdentity, Seq: 5, Body: 42},
	}

	res, err := shard.TickSystem("sig.pingLast", cardinal.TickInput{Inputs: inputs})
	require.NoError(t, err)

	codes := make([]cardinal.ReplyCode, 0, len(res.Replies))
	for _, reply := range res.Replies {
		codes = append(codes, reply.Code)
	}

	assert.Equal(t, []cardinal.ReplyCode{
		cardinal.CodeOK, cardinal.CodeOK, cardinal.CodeUnknown, cardinal.CodeUnknown, cardinal.CodeUnknown,
	}, codes)

	trace, ok := cardinal.GetSingleton[sigTrace](shard)
	require.True(t, ok)
	assert.Equal(t, []string{"last 7", "last 8"}, slices.Collect(trace.Lines.Values()))

	res, err = shard.Tick(cardinal.TickInput{Inputs: inputs[:1]})
	require.NoError(t, err)
	assert.Equal(t, cardinal.CodeUnknown, res.Replies[0].Code, "a whole tick takes External signals only")
}
