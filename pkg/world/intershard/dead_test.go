package intershard_test

import (
	"context"
	"slices"
	"strconv"
	"testing"

	"github.com/nats-io/nats.go/jetstream"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/pkg/world"
	"github.com/argus-labs/world-engine/pkg/world/intershard"
	"github.com/argus-labs/world-engine/pkg/world/wire"
)

// The tests in this file are exit criterion 7 and section 6 of DESIGN.md: what happens to a
// message that cannot be applied.

// ghost is a sender that exists only as bytes the test publishes: it lets a test say exactly
// what an envelope holds, including what no link would send.
type ghost struct {
	t       *testing.T
	js      jetstream.JetStream
	to      *node
	addr    world.Address
	history uint64
}

func newGhost(t *testing.T, js jetstream.JetStream, to *node) *ghost {
	t.Helper()

	return &ghost{t: t, js: js, to: to, addr: "world.ghost", history: 77}
}

// envelope returns the bytes of an envelope, written field by field.
func (g *ghost) envelope(from, to world.Address, tick uint64, typ string, body []byte) []byte {
	var b []byte

	b = wire.AppendString(b, intershard.EnvFrom, from)
	b = wire.AppendString(b, intershard.EnvTo, to)
	b = wire.AppendFixed64(b, intershard.EnvHistory, g.history)
	b = wire.AppendUint(b, intershard.EnvTick, tick)
	b = wire.AppendString(b, intershard.EnvType, typ)

	b, start := wire.BeginMessage(b, intershard.EnvBody)
	b = append(b, body...)

	return wire.EndField(b, intershard.EnvBody, start)
}

// east returns the encoding of an East message, as the receiver's own codec writes it.
func (g *ghost) east(n uint64) []byte {
	g.t.Helper()

	codec, err := wire.CodecFor[East](g.to.catalog)
	require.NoError(g.t, err)

	return codec.Append(nil, &East{N: n, Nonce: 1000 + n})
}

// publish stores bytes in the receiver's inbox stream on the ghost's subject.
func (g *ghost) publish(data []byte) {
	g.t.Helper()

	ctx, cancel := context.WithTimeout(context.Background(), waitLimit)
	defer cancel()

	_, err := g.js.Publish(ctx, inboxSubject(g.to.addr, g.addr), data)
	require.NoError(g.t, err)
}

// send publishes a well-addressed envelope from the ghost with the given tick as its ID.
func (g *ghost) send(tick uint64, typ string, body []byte) {
	g.t.Helper()
	g.publish(g.envelope(g.addr, g.to.addr, tick, typ, body))
}

// deadLetters returns the reasons of the dead letters in a node's dead-letter stream, in order.
func deadLetters(t *testing.T, js jetstream.JetStream, n *node) []intershard.DeadReason {
	t.Helper()

	ctx, cancel := context.WithTimeout(context.Background(), waitLimit)
	defer cancel()

	stream, err := js.Stream(ctx, deadStream(n.addr))
	require.NoError(t, err)

	info, err := stream.Info(ctx)
	require.NoError(t, err)

	var reasons []intershard.DeadReason

	for seq := info.State.FirstSeq; seq <= info.State.LastSeq && info.State.Msgs > 0; seq++ {
		raw, err := stream.GetMsg(ctx, seq)
		require.NoError(t, err)
		require.NotEmpty(t, raw.Header.Get(intershard.HeaderDeadSubject)+raw.Header.Get(intershard.HeaderDeadDetail))

		reasons = append(reasons, intershard.DeadReason(raw.Header.Get(intershard.HeaderDeadReason)))
	}

	return reasons
}

// marks returns the marks in a node's Inbox, by key.
func marks(t *testing.T, n *node) map[string]world.OutboxID {
	t.Helper()

	inbox, ok := world.GetSingleton[intershard.Inbox](n.shard)
	require.True(t, ok)

	out := make(map[string]world.OutboxID)
	for key, mark := range inbox.Marks.All() {
		out[key] = mark.ID()
	}

	return out
}

// owed returns the keys of the dead letters a node's Inbox records as owed.
func owed(t *testing.T, n *node) []string {
	t.Helper()

	inbox, ok := world.GetSingleton[intershard.Inbox](n.shard)
	require.True(t, ok)

	return slices.Sorted(inbox.Owed.Keys())
}

// owedKeys returns the keys Inbox gives the dead letters of messages first to first+count-1 of
// one tick of a sender.
func owedKeys(sender *node, tick uint64, count uint32) []string {
	keys := make([]string, 0, count)

	for seq := range count {
		keys = append(keys, markKey(sender.addr, sender.history)+"/"+strconv.FormatUint(tick, 10)+"/"+
			strconv.FormatUint(uint64(seq), 10))
	}

	return keys
}

// drained ticks a node until its inbox stream holds nothing.
func drained(t *testing.T, js jetstream.JetStream, n *node) {
	t.Helper()

	pump(t, func() bool {
		state, ok := streamState(t, js, inboxStream(n.addr))

		return ok && state.Msgs == 0
	}, "the inbox stream to drain", n)
}

// TestDeadLetters sends a receiver everything it cannot apply, and then something it can.
func TestDeadLetters(t *testing.T) {
	t.Parallel()

	b := startBroker(t)
	js := b.admin(t)

	// The receiver takes East. It also declares an event, which a message may name by mistake.
	west := newNode(t, b, "world.west", mail{west: true, extra: []world.Part{world.Event[Receipt]()}}).start()
	await(t, func() bool { return west.link.Stats().Sessions > 0 }, "west's first session")
	west.step()

	g := newGhost(t, js, west)
	key := markKey(g.addr, g.history)

	// Four that name the ghost and an ID, and cannot be applied: the mark passes each.
	g.send(1, "mail.Nothing", nil)
	g.send(2, "mail.Receipt", nil)
	g.send(3, "mail.Send", nil)
	g.send(4, "mail.East", []byte{0x08, 0xff})

	// Three that name no sender and ID that can be trusted: no mark moves.
	g.publish([]byte{0xff, 0xff, 0xff})
	g.publish(g.envelope("world.other", west.addr, 90, "mail.East", g.east(1)))
	g.publish(g.envelope(g.addr, "world.elsewhere", 91, "mail.East", g.east(1)))

	// One that is fine, and one that is fine but at an ID the mark has passed.
	g.send(5, "mail.East", g.east(1))
	g.send(3, "mail.East", g.east(2))

	drained(t, js, west)

	require.Equal(t, []intershard.DeadReason{
		intershard.DeadUnknownType, intershard.DeadNotCommand, intershard.DeadForbidden, intershard.DeadUndecodable,
		intershard.DeadMalformed, intershard.DeadSender, intershard.DeadMisrouted,
	}, deadLetters(t, js, west))

	stats := west.link.Stats()
	require.Equal(t, uint64(9), stats.Received)
	require.Equal(t, uint64(7), stats.DeadLetters)
	require.Equal(t, uint64(5), stats.Admitted, "four marks alone and one message")
	require.Equal(t, uint64(1), stats.Applied)
	require.Equal(t, uint64(1), stats.Duplicates)
	require.Zero(t, stats.RepliesNotOK, "nothing that cannot be applied reached the shard as a command")

	// Only the one good message reached a system.
	got, _ := west.ledger().Got.Get(string(g.addr))
	require.Equal(t, uint64(1), got.Count)
	require.Equal(t, uint64(1), got.Last)

	// The ghost's mark is at the last ID taken. The sender another envelope claimed to be from
	// has no mark at all: a forged envelope cannot suppress someone else's messages.
	require.Equal(t, map[string]world.OutboxID{key: {Tick: 5}}, marks(t, west))

	// Two more, and a crash after the tick that passed them was durable and before either was
	// acknowledged: both are delivered again.
	g.send(6, "mail.Nothing", nil)
	g.publish([]byte{0xff})
	await(t, func() bool { return west.link.Stats().Queued == 2 }, "the two to be queued")

	west.tick()
	west.sync()
	west.crash(machineCrash)
	west.start()

	drained(t, js, west)

	// The one the mark had passed is a repeat: nobody looks at it again, and it is not
	// dead-lettered twice. The one with no ID cannot be recognised and is.
	stats = west.link.Stats()
	require.Equal(t, uint64(2), stats.Received)
	require.Equal(t, uint64(1), stats.Duplicates)
	require.Equal(t, uint64(1), stats.DeadLetters)
	require.Equal(t, map[string]world.OutboxID{key: {Tick: 6}}, marks(t, west))

	reasons := deadLetters(t, js, west)
	require.Len(t, reasons, 10)
	require.Equal(
		t,
		[]intershard.DeadReason{intershard.DeadUnknownType, intershard.DeadMalformed, intershard.DeadMalformed},
		reasons[7:],
	)
}

// Receipt is an event of the receiver, for the test of a message that names a type which is
// not a command.
type Receipt struct {
	N uint64
}

// TestPoisonMessage is window W6: a message that makes its tick panic is never applied and never
// delivered again, and neither are the messages that shared its tick.
func TestPoisonMessage(t *testing.T) {
	t.Parallel()

	const poison = 501

	p := newPair(t, func(_, west *node) { west.mail.poison = poison })

	// Three messages in one tick of west: nonces 500, 501 and 502. The middle one is the poison.
	p.arrive(t, 3, poison-1)

	aborts := 0

	res := p.west.step()
	p.west.sync()
	p.west.durable()

	for _, reply := range res.Replies {
		if _, shard := reply.Sender.Address(); shard && reply.Code == world.CodeInternal {
			aborts++
		}
	}

	require.Equal(t, 3, aborts, "the journal ran the tick again without its three commands")
	require.Zero(t, p.west.gotFrom(p.east).Count, "a command of the aborted tick was applied")

	key := markKey(p.east.addr, p.east.history)
	require.Contains(t, marks(t, p.west), key, "the marks did not move with the retried tick")

	// The retried tick itself recorded the three dead letters as owed, beside the marks.
	posted := uint64(p.east.shard.TickNum())
	require.Equal(t, owedKeys(p.east, posted, 3), owed(t, p.west))

	drained(t, p.js, p.west)

	require.Equal(
		t,
		[]intershard.DeadReason{intershard.DeadAborted, intershard.DeadAborted, intershard.DeadAborted},
		deadLetters(t, p.js, p.west),
	)
	pump(t, func() bool { return len(owed(t, p.west)) == 0 }, "the debts to be forgotten", p.west)

	stats := p.west.link.Stats()
	require.Equal(t, uint64(3), stats.DeadLetters)
	require.Zero(t, stats.DeadLettersOwed)
	require.Equal(t, uint64(3), stats.RepliesNotOK)
	require.Equal(t, uint64(3), stats.Admitted)
	require.Zero(t, stats.Applied)

	// The sender's next message is applied: the poison did not block the queue behind it.
	p.post(t, 1, 900)
	pump(t, func() bool { return p.west.gotFrom(p.east).Count == 1 }, "the message after the poison", p.east, p.west)

	got := p.west.gotFrom(p.east)
	require.Equal(t, uint64(4), got.Last, "west applied the fourth message, and only it")

	drained(t, p.js, p.west)

	// Nothing comes back after a restart, from the stream or from the log.
	p.west.sync()
	p.west.crash(machineCrash)
	p.west.start()

	for range 20 {
		p.west.step()
	}

	await(t, func() bool { return p.west.link.Stats().Sessions > 0 }, "west's session")

	require.Zero(t, p.west.link.Stats().Received, "a poison message was delivered again")
	require.Equal(t, uint64(1), p.west.gotFrom(p.east).Count)
	require.Len(t, deadLetters(t, p.js, p.west), 3)
}

// TestPoisonMessageIsNotRedeliveredForEver crashes the receiver between the poison tick becoming
// durable and anything being told to the broker. The messages come again, are found below the
// mark and are not offered to the shard again: the mark, which is state, is what stops the loop.
// Their dead letters, which the poison tick recorded as owed, go out in the next life.
func TestPoisonMessageIsNotRedeliveredForEver(t *testing.T) {
	t.Parallel()

	const poison = 501

	for _, kind := range []crashKind{machineCrash, processCrash} {
		t.Run(kind.String(), func(t *testing.T) {
			t.Parallel()

			p := newPair(t, func(_, west *node) { west.mail.poison = poison })

			p.arrive(t, 3, poison-1)
			p.west.tick()
			p.west.sync()

			require.Zero(t, p.west.link.Stats().BrokerAcks)
			require.Equal(t, uint64(3), p.inbox(t).Msgs)
			require.Len(t, owed(t, p.west), 3)

			p.west.crash(kind)
			p.west.start()

			require.Equal(t, 3, p.west.link.Stats().DeadLettersOwed, "the debts are state")

			drained(t, p.js, p.west)

			stats := p.west.link.Stats()
			require.Equal(t, uint64(3), stats.Duplicates)
			require.Zero(t, stats.Admitted, "a message of the poison tick was offered to the shard again")
			require.Zero(t, p.west.gotFrom(p.east).Count)

			require.Equal(
				t,
				[]intershard.DeadReason{intershard.DeadAborted, intershard.DeadAborted, intershard.DeadAborted},
				deadLetters(t, p.js, p.west),
			)
			require.Empty(t, owed(t, p.west))
			require.Zero(t, p.west.link.Stats().DeadLettersOwed)
		})
	}
}

// TestOwedDeadLettersAfterTheBrokerHasThem crashes the receiver after the dead letters of a poison
// tick are in the broker and before the tick that forgets their debts is durable. A crash that
// loses that tick finds the debts again and publishes the same dead letters under the same broker
// IDs, which the broker drops as duplicates; one that keeps it finds no debt, and the messages are
// plain repeats. Either way there are three dead letters, once each, and nothing owed.
func TestOwedDeadLettersAfterTheBrokerHasThem(t *testing.T) {
	t.Parallel()

	const poison = 501

	for _, kind := range []crashKind{machineCrash, processCrash} {
		t.Run(kind.String(), func(t *testing.T) {
			t.Parallel()

			p := newPair(t, func(_, west *node) { west.mail.poison = poison })

			p.arrive(t, 3, poison-1)
			p.west.tick()
			p.west.sync()
			p.west.durable()

			// The dead letters are in the broker, and the link hands their deliveries back to the
			// tick loop: the messages stay in the stream until the debts are forgotten durably.
			await(t, func() bool { return p.west.link.Returned() == 3 }, "the three dead letters")
			require.Len(t, deadLetters(t, p.js, p.west), 3)
			require.Equal(t, uint64(3), p.inbox(t).Msgs)

			// The tick that forgets the debts is written and not synced.
			p.west.storage.hold()

			res := p.west.tick()
			p.west.storage.waitBlocked()
			p.west.durable()

			require.Len(t, res.Replies, 3, "a Buried signal for each")
			require.Empty(t, owed(t, p.west))
			require.Zero(t, p.west.link.Stats().BrokerAcks)

			p.west.crash(kind)
			p.west.start()

			if kind == machineCrash {
				require.Len(t, owed(t, p.west), 3, "the tick that forgot the debts was lost")
			} else {
				require.Empty(t, owed(t, p.west), "the tick that forgot the debts was kept")
			}

			drained(t, p.js, p.west)

			require.Equal(
				t,
				[]intershard.DeadReason{intershard.DeadAborted, intershard.DeadAborted, intershard.DeadAborted},
				deadLetters(t, p.js, p.west),
			)
			require.Empty(t, owed(t, p.west))
			require.Zero(t, p.west.link.Stats().Admitted)
			require.Zero(t, p.west.gotFrom(p.east).Count)
		})
	}
}

// TestInboundRepliesThatAreNotOK covers the replies a system or the shard gives an inbound
// command: none goes back to the sender.
func TestInboundRepliesThatAreNotOK(t *testing.T) {
	t.Parallel()

	t.Run("unhandled", func(t *testing.T) {
		t.Parallel()

		p := newPair(t, func(_, west *node) { west.mail.deaf = true })

		p.post(t, 2, 100)
		drainedPair(t, p)

		require.Equal(
			t,
			[]intershard.DeadReason{intershard.DeadUnhandled, intershard.DeadUnhandled},
			deadLetters(t, p.js, p.west),
		)

		stats := p.west.link.Stats()
		require.Equal(t, uint64(2), stats.RepliesNotOK)
		require.Equal(t, uint64(2), stats.DeadLetters)
		require.Zero(t, stats.Applied)
		require.Zero(t, p.east.outbox(), "the sender is done with a message the broker accepted")
	})

	t.Run("rejected", func(t *testing.T) {
		t.Parallel()

		p := newPair(t, func(_, west *node) { west.mail.refuse = 101 })

		p.post(t, 3, 100)
		drainedPair(t, p)

		// A rejection is the system's answer, not a failure to deliver: no dead letter.
		require.Empty(t, deadLetters(t, p.js, p.west))

		stats := p.west.link.Stats()
		require.Equal(t, uint64(1), stats.RepliesNotOK)
		require.Equal(t, uint64(2), stats.Applied)
		require.Equal(t, uint64(3), stats.Admitted)
		require.Equal(t, uint64(2), p.west.gotFrom(p.east).Count)
	})
}

// drainedPair ticks both shards until east's outbox and west's stream are empty.
func drainedPair(t *testing.T, p *pair) {
	t.Helper()

	pump(t, func() bool {
		return p.east.outbox() == 0 && p.east.sentTo(p.west).Count > 0 && p.inbox(t).Msgs == 0 &&
			p.west.link.Stats().BrokerAcks == p.east.sentTo(p.west).Count
	}, "the messages to be dealt with", p.east, p.west)
}

// TestUnroutableAddress posts to something that is not a shard address.
func TestUnroutableAddress(t *testing.T) {
	t.Parallel()

	b := startBroker(t)
	js := b.admin(t)

	east := newNode(t, b, "world.east", mail{}).start()
	nowhere := &node{addr: "No Such Place"}

	east.step(east.send(nowhere, 2, 100))

	pump(t, func() bool { return east.outbox() == 0 }, "the outbox to drain", east)

	// It is in east's own dead letters, and out of the outbox like any message.
	require.Equal(
		t,
		[]intershard.DeadReason{intershard.DeadUnroutable, intershard.DeadUnroutable},
		deadLetters(t, js, east),
	)

	stats := east.link.Stats()
	require.Equal(t, uint64(2), stats.Unroutable)
	require.Equal(t, uint64(2), stats.AcksCommitted)
	require.Zero(t, stats.OutboxDepth)
}
