package intershard_test

import (
	"context"
	"maps"
	"slices"
	"strconv"
	"testing"

	"github.com/nats-io/nats.go/jetstream"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/world"
	"github.com/argus-labs/world-engine/world/intershard"
	"github.com/argus-labs/world-engine/world/wire"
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
	epoch   uint64
}

func newGhost(t *testing.T, js jetstream.JetStream, to *node) *ghost {
	t.Helper()

	return &ghost{t: t, js: js, to: to, addr: "world.ghost", history: 77, epoch: 1}
}

// envelope returns the bytes of a durable envelope, written field by field.
func (g *ghost) envelope(from, to world.Address, tick uint64, typ string, body []byte) []byte {
	var b []byte

	b = wire.AppendString(b, intershard.EnvFrom, from)
	b = wire.AppendString(b, intershard.EnvTo, to)
	b = wire.AppendFixed64(b, intershard.EnvHistory, g.history)
	b = wire.AppendUint(b, intershard.EnvStreamEpoch, g.epoch)
	b = wire.AppendUint(b, intershard.EnvTick, tick)
	b = wire.AppendString(b, intershard.EnvType, typ)

	b, start := wire.BeginMessage(b, intershard.EnvBody)
	b = append(b, body...)

	return wire.EndField(b, intershard.EnvBody, start)
}

// liveEnvelope returns the bytes of a live envelope, which must be rejected on a durable stream.
func (g *ghost) liveEnvelope(from, to world.Address, typ string, body []byte) []byte {
	var b []byte

	b = wire.AppendString(b, intershard.EnvFrom, from)
	b = wire.AppendString(b, intershard.EnvTo, to)
	b = wire.AppendBool(b, intershard.EnvLive, true)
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

	ctx, cancel := context.WithTimeout(g.t.Context(), waitLimit)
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

	ctx, cancel := context.WithTimeout(t.Context(), waitLimit)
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

	inbox := readVar[intershard.Inbox](t, n.shard, "isc.Inbox")

	out := make(map[string]world.OutboxID, len(inbox.Marks))
	for key, mark := range inbox.Marks {
		out[key] = mark.ID()
	}

	return out
}

// owed returns the sorted keys of the dead letters a node's Inbox records as owed.
func owed(t *testing.T, n *node) []string {
	t.Helper()

	inbox := readVar[intershard.Inbox](t, n.shard, "isc.Inbox")

	return slices.Sorted(maps.Keys(inbox.Owed))
}

// owedKeys returns the broker IDs for messages 0..count-1 posted by sender in (epoch, tick).
func owedKeys(sender *node, epoch, tick uint64, count uint32) []string {
	keys := make([]string, 0, count)

	for seq := range count {
		keys = append(keys, markKey(sender.addr, sender.history)+"/"+
			strconv.FormatUint(epoch, 10)+"/"+
			strconv.FormatUint(tick, 10)+"/"+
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

// Receipt is an event of the receiver, for the test of a message that names a type which is
// neither a command nor an input.
type Receipt struct {
	N uint64
}

// TestDeadLetters sends a receiver everything it cannot apply, and then something it can.
func TestDeadLetters(t *testing.T) {
	t.Parallel()

	b := startBroker(t)
	js := b.admin(t)

	// The receiver takes East. It also declares an event, which a message may name by mistake.
	west := newNode(t, b, "world.west", mail{
		west: true,
		setup: func(reg *world.Registry) func(*world.Context) {
			_ = world.NewEvent[Receipt](reg, "mail.Receipt")

			return nil
		},
	}).start()
	await(t, func() bool { return west.link.Stats().Sessions > 0 }, "west's first session")
	west.step()

	g := newGhost(t, js, west)
	key := markKey(g.addr, g.history)

	// Four that name the ghost and an ID, and cannot be applied: the mark passes each.
	g.send(1, "mail.Nothing", nil)
	g.send(2, "mail.Receipt", nil)
	g.send(3, "mail.Send", nil)
	g.send(4, "mail.East", []byte{0x08, 0xff})

	// Four that name no sender and ID that can be trusted (including a live envelope placed on
	// the durable stream): no mark moves.
	g.publish([]byte{0xff, 0xff, 0xff})
	g.publish(g.liveEnvelope(g.addr, west.addr, "mail.East", g.east(1)))
	g.publish(g.envelope("world.other", west.addr, 90, "mail.East", g.east(1)))
	g.publish(g.envelope(g.addr, "world.elsewhere", 91, "mail.East", g.east(1)))

	// One that is fine, and one that is fine but at an ID the mark has passed.
	g.send(5, "mail.East", g.east(1))
	g.send(3, "mail.East", g.east(2))

	drained(t, js, west)

	require.Equal(t, []intershard.DeadReason{
		intershard.DeadUnknownType, intershard.DeadNotCommand, intershard.DeadForbidden, intershard.DeadUndecodable,
		intershard.DeadMalformed, intershard.DeadMalformed, intershard.DeadSender, intershard.DeadMisrouted,
	}, deadLetters(t, js, west))

	stats := west.link.Stats()
	require.Equal(t, uint64(10), stats.Received)
	require.Equal(t, uint64(8), stats.DeadLetters)
	require.Equal(t, uint64(5), stats.Admitted, "four marks alone and one message")
	require.Equal(t, uint64(1), stats.Applied)
	require.Equal(t, uint64(1), stats.Duplicates)
	require.Zero(t, stats.RepliesNotOK, "nothing that cannot be applied reached the shard as a command")

	// Only the one good message reached Update.
	got := west.ledger().Got[string(g.addr)]
	require.Equal(t, uint64(1), got.Count)
	require.Equal(t, uint64(1), got.Last)

	// The ghost's mark is at the last ID taken. The sender another envelope claimed to be from
	// has no mark at all: a forged envelope cannot suppress someone else's messages.
	require.Equal(t, map[string]world.OutboxID{key: {Epoch: 1, Tick: 5}}, marks(t, west))

	// A mark-only dead letter whose tick became durable before ack is redelivered after crash
	// and recognized as a repeat (not dead-lettered twice). A malformed message queued before
	// crash has no mark and is dead-lettered again after restart.
	g.send(6, "mail.Nothing", nil)
	await(t, func() bool { return west.link.Stats().Queued == 1 }, "mark-only dead letter to be queued")

	west.tick()
	west.sync()

	// Publish a malformed message that gets examined into the queue right before crash (unacked).
	g.publish([]byte{0xff})
	await(t, func() bool { return west.link.Stats().Queued == 1 }, "malformed message to be queued")

	west.crash()
	west.start()

	drained(t, js, west)

	stats = west.link.Stats()
	require.Equal(t, uint64(2), stats.Received)
	require.Equal(t, uint64(1), stats.Duplicates)
	require.Equal(t, uint64(1), stats.DeadLetters)
	require.Equal(t, map[string]world.OutboxID{key: {Epoch: 1, Tick: 6}}, marks(t, west))

	reasons := deadLetters(t, js, west)
	require.Len(t, reasons, 11)
	require.Equal(
		t,
		[]intershard.DeadReason{intershard.DeadUnknownType, intershard.DeadMalformed, intershard.DeadMalformed},
		reasons[8:],
	)
}

// TestPoisonMessage is window W6 in v3: a message that makes its tick panic halts the world,
// records its admitted durable msgIDs in halt.json, and on restart Recovered(..., poisoned)
// dead-letters those messages with DeadPanicked and advances Inbox.Marks without running the
// fatal command. Messages behind it flow through cleanly.
func TestPoisonMessage(t *testing.T) {
	t.Parallel()

	const poison = 501

	p := newPair(t, func(_, west *node) { west.mail.poison = poison })

	// Three messages in one tick of west: nonces 500, 501 and 502. The middle one is the poison.
	postedTick := p.arrive(t, 3, poison-1)

	beforeTick := p.west.shard.TickNum()

	_, err := p.west.tryTick()
	require.ErrorIs(t, err, world.ErrTickPanicked)
	require.Error(t, p.west.shard.Halted())
	require.Equal(t, beforeTick, p.west.shard.TickNum(), "a panicked tick must not advance TickNum")
	require.Zero(t, p.west.link.Stats().BrokerAcks, "a panicked tick must not ack JetStream")
	require.Equal(t, uint64(3), p.inbox(t).Msgs)

	// halt.json recorded the three admitted durable broker IDs against the last durable snapshot.
	snapTick := p.west.writer.durableTick()
	rec, halted := p.west.store.checkHalt(snapTick)
	require.True(t, halted)
	require.Equal(t, owedKeys(p.east, p.east.streamEpoch, uint64(postedTick), 3), rec.LinkMsgIDs)

	// Restart west: Recovered receives poisoned from halt.json, dead-letters all three with
	// DeadPanicked, and advances Inbox.Marks without re-running the fatal command.
	p.west.crash()
	p.west.start()

	drained(t, p.js, p.west)

	require.Equal(
		t,
		[]intershard.DeadReason{intershard.DeadPanicked, intershard.DeadPanicked, intershard.DeadPanicked},
		deadLetters(t, p.js, p.west),
	)
	require.Zero(t, p.west.gotFrom(p.east).Count)

	key := markKey(p.east.addr, p.east.history)
	require.Equal(t, world.OutboxID{Epoch: p.east.streamEpoch, Tick: postedTick, Seq: 2}, marks(t, p.west)[key])

	// Once a post-recovery snapshot finishes, halt.json is cleared.
	_, stillHalted := p.west.store.checkHalt(snapTick)
	require.False(t, stillHalted)

	stats := p.west.link.Stats()
	require.Equal(t, uint64(3), stats.DeadLetters)
	require.Equal(t, uint64(3), stats.Admitted)
	require.Zero(t, stats.Applied)
	require.Equal(t, uint64(3), stats.BrokerAcks)

	// The sender's next message is applied: the poison did not block the queue behind it.
	p.post(t, 1, 900)
	pump(t, func() bool { return p.west.gotFrom(p.east).Count == 1 }, "the message after the poison", p.east, p.west)

	got := p.west.gotFrom(p.east)
	require.Equal(t, uint64(4), got.Last, "west applied the fourth message, and only it")

	drained(t, p.js, p.west)

	// Nothing comes back after another restart.
	p.west.sync()
	p.west.crash()
	p.west.start()

	for range 20 {
		p.west.step()
	}

	await(t, func() bool { return p.west.link.Stats().Sessions > 0 }, "west's session")

	require.Zero(t, p.west.link.Stats().Received, "a poison message was delivered again")
	require.Equal(t, uint64(1), p.west.gotFrom(p.east).Count)
	require.Len(t, deadLetters(t, p.js, p.west), 3)
}

// TestPoisonCrashBeforePostRecoverySnapshot verifies that if the receiver crashes again after
// restarting with poisoned IDs (before its post-recovery snapshot completes), halt.json remains
// intact so the next restart still dead-letters the poisoned messages without running the fatal
// command and deduplicates the dead letters in JetStream.
func TestPoisonCrashBeforePostRecoverySnapshot(t *testing.T) {
	t.Parallel()

	const poison = 501

	p := newPair(t, func(_, west *node) { west.mail.poison = poison })

	p.arrive(t, 3, poison-1)

	_, err := p.west.tryTick()
	require.ErrorIs(t, err, world.ErrTickPanicked)

	// First restart: hold snapshots so the mark-only tick never becomes durable before crashing.
	p.west.crash()
	p.west.start()
	await(t, func() bool { return p.west.link.Stats().Queued == 3 }, "redelivered poisoned messages")

	p.west.writer.hold()
	res := p.west.step()
	require.True(t, res.SnapshotNeeded, "mark-only Arrived for poisoned messages must require snapshot")
	p.west.writer.waitBlocked()
	require.Zero(t, p.west.link.Stats().BrokerAcks)

	// Crash before snapshot finishes: halt.json was NOT cleared, and JetStream still holds all 3.
	p.west.crash()
	p.west.start()

	drained(t, p.js, p.west)

	require.Zero(t, p.west.gotFrom(p.east).Count)
	require.Equal(
		t,
		[]intershard.DeadReason{intershard.DeadPanicked, intershard.DeadPanicked, intershard.DeadPanicked},
		deadLetters(t, p.js, p.west),
	)
}

// TestOwedDeadLettersRecovery verifies that an Inbox containing owed dead letters (from a
// restored snapshot) publishes those dead letters when repeats arrive, admits Buried inputs to
// clear Inbox.Owed, and holds the JetStream ack until the Buried tick is durable.
func TestOwedDeadLettersRecovery(t *testing.T) {
	t.Parallel()

	p := newPair(t, nil)

	postedTick := p.arrive(t, 2, 100)
	keys := owedKeys(p.east, p.east.streamEpoch, uint64(postedTick), 2)
	mKey := markKey(p.east.addr, p.east.history)

	// Simulate a snapshot where Inbox.Marks already passed the two messages and Inbox.Owed records
	// their dead letters as owed.
	require.NoError(t, p.west.shard.Do(func(*world.Context) {
		g, ok := p.west.shard.Game().(*mailGame)
		require.True(t, ok)

		inbox := g.isc.Inbox.Mut()
		if inbox.Marks == nil {
			inbox.Marks = make(map[string]intershard.Mark)
		}

		if inbox.Owed == nil {
			inbox.Owed = make(map[string]intershard.Debt)
		}

		inbox.Marks[mKey] = intershard.Mark{
			Epoch: p.east.streamEpoch, Tick: uint64(postedTick), Seq: 1,
		}

		for _, k := range keys {
			inbox.Owed[k] = intershard.Debt{
				Reason: string(intershard.DeadPanicked),
				Tick:   uint64(p.west.shard.TickNum()),
			}
		}
	}))
	p.west.snapshotNow()
	p.west.crash()
	p.west.start()

	require.Equal(t, 2, p.west.link.Stats().DeadLettersOwed)

	// Run one tick to recognize repeats and trigger the acknowledger to bury owed dead letters.
	await(t, func() bool { return p.west.link.Stats().Queued == 2 }, "redeliveries queued")
	p.west.step()

	// Dead letters are published to JetStream, and the deliveries return to the tick loop as
	// verdictBuried while still unacked in the inbox stream.
	await(t, func() bool { return p.west.link.Returned() == 2 }, "the two owed dead letters")
	require.Equal(
		t,
		[]intershard.DeadReason{intershard.DeadPanicked, intershard.DeadPanicked},
		deadLetters(t, p.js, p.west),
	)
	require.Equal(t, uint64(2), p.inbox(t).Msgs, "inbox messages wait for durable Buried")

	// Hold snapshot on the Buried tick and verify ack waits for durability.
	p.west.writer.hold()
	res := p.west.step()
	require.True(t, res.SnapshotNeeded)
	p.west.writer.waitBlocked()
	require.Empty(t, owed(t, p.west))
	require.Zero(t, p.west.link.Stats().BrokerAcks)

	// Crash before the Buried tick's snapshot completes: debts survive and converge cleanly.
	p.west.crash()
	p.west.start()
	require.Equal(t, keys, owed(t, p.west))

	drained(t, p.js, p.west)

	require.Empty(t, owed(t, p.west))
	require.Zero(t, p.west.link.Stats().DeadLettersOwed)
	require.Equal(
		t,
		[]intershard.DeadReason{intershard.DeadPanicked, intershard.DeadPanicked},
		deadLetters(t, p.js, p.west),
	)
	require.Zero(t, p.west.gotFrom(p.east).Count)
}

// TestInboundRepliesThatAreNotOK covers the replies Update or the shard gives an inbound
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

		// A rejection is the game's answer, not a failure to deliver: no dead letter.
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
