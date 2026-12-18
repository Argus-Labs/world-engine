package intershard_test

import (
	"context"
	"testing"
	"time"

	"github.com/nats-io/nats.go/jetstream"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/world"
	"github.com/argus-labs/world-engine/world/intershard"
)

// The tests in this file are the crash windows of DESIGN.md, section 5, one at a time and at a
// chosen instant. East posts and west receives.

const shortWindow = 100 * time.Millisecond

// pair is a broker with a sender and a receiver on it.
type pair struct {
	b    *broker
	js   jetstream.JetStream
	east *node
	west *node
}

func newPair(t *testing.T, tune func(east, west *node)) *pair {
	t.Helper()

	b := startBroker(t)
	p := &pair{b: b, js: b.admin(t)}
	p.east = newNode(t, b, "world.east", mail{})
	p.west = newNode(t, b, "world.west", mail{west: true})

	if tune != nil {
		tune(p.east, p.west)
	}

	p.east.start()
	p.west.start()

	// The receiver's stream exists from its first session on. Until then a publish has nowhere
	// to go, and a test that asserts "nothing was published" would pass for the wrong reason.
	await(t, func() bool {
		_, ok := streamState(t, p.js, inboxStream(p.west.addr))

		return ok && p.west.link.Stats().Sessions > 0
	}, "the receiver's inbox stream")

	// One baseline tick each, snapshotted and reported durable.
	for _, n := range []*node{p.east, p.west} {
		n.step()
		n.sync()
		n.durable()
	}

	return p
}

// inbox returns the state of the receiver's inbox stream.
func (p *pair) inbox(t *testing.T) jetstream.StreamState {
	t.Helper()

	state, ok := streamState(t, p.js, inboxStream(p.west.addr))
	require.True(t, ok)

	return state
}

// post makes east post count messages to west in a tick that is snapshotted and reported durable.
func (p *pair) post(t *testing.T, count uint32, nonce uint64) world.TickNum {
	t.Helper()

	res := p.east.tick(p.east.send(p.west, count, nonce))
	p.east.sync()
	p.east.durable()

	return res.Tick
}

// published waits until the broker has accepted n messages from this life of east.
func (p *pair) published(t *testing.T, n uint64) {
	t.Helper()

	await(t, func() bool { return p.east.link.Stats().Published == n }, "the broker to accept east's messages")
}

// settle ticks both shards until everything east posted has been applied by west, east's outbox
// is empty and west's stream holds nothing, and then checks the correspondence.
func (p *pair) settle(t *testing.T) {
	t.Helper()

	pump(t, func() bool { return settled(t, p.js, p.east, p.west) }, "east's messages to be applied and acknowledged",
		p.east, p.west)
	requireCorrespondence(t, p.east, p.west)
}

// last returns the newest message in west's inbox stream, as the broker stores it.
func (p *pair) last(t *testing.T) *jetstream.RawStreamMsg {
	t.Helper()

	ctx, cancel := context.WithTimeout(t.Context(), waitLimit)
	defer cancel()

	stream, err := p.js.Stream(ctx, inboxStream(p.west.addr))
	require.NoError(t, err)

	raw, err := stream.GetMsg(ctx, p.inbox(t).LastSeq)
	require.NoError(t, err)

	return raw
}

// repeat publishes a stored message again, under its own broker ID, until the broker stores it
// a second time: the duplicate window of that message, and of every message published before
// it, has then passed. It waits on the broker's own verdict, not on a clock. A publish the
// broker calls a duplicate stores nothing.
func (p *pair) repeat(t *testing.T, raw *jetstream.RawStreamMsg) {
	t.Helper()

	ctx, cancel := context.WithTimeout(t.Context(), waitLimit)
	defer cancel()

	id := raw.Header.Get(jetstream.MsgIDHeader)
	require.NotEmpty(t, id)

	await(t, func() bool {
		ack, err := p.js.Publish(ctx, raw.Subject, raw.Data, jetstream.WithMsgID(id))
		require.NoError(t, err)

		return !ack.Duplicate
	}, "the duplicate window to pass")
}

// arrive posts count messages from east and waits until west's reader has all of them queued
// for the tick loop. West is not ticked, so its next tick takes them all.
func (p *pair) arrive(t *testing.T, count uint32, nonce uint64) world.TickNum {
	t.Helper()

	tick := p.post(t, count, nonce)
	await(t, func() bool { return p.west.link.Stats().Queued == int(count) }, "west's reader to queue the messages")

	return tick
}

// TestSenderCrashBeforePublish is window W1.
func TestSenderCrashBeforePublish(t *testing.T) {
	t.Parallel()

	t.Run("durable and not yet handed to the link", func(t *testing.T) {
		t.Parallel()

		p := newPair(t, nil)

		p.east.tick(p.east.send(p.west, 3, 100))
		p.east.sync()

		// The snapshot has the tick. The host died before it told the link.
		require.Zero(t, p.east.link.Stats().Released)
		require.Zero(t, p.inbox(t).LastSeq, "a message was published before its tick was reported durable")

		p.east.crash()
		p.east.start()

		require.Equal(t, 3, p.east.outbox(), "the posted messages did not survive the crash")

		p.settle(t)

		require.Equal(t, uint64(3), p.west.gotFrom(p.east).Count)
		require.Equal(t, uint64(3), p.inbox(t).LastSeq, "each message reached the broker once")
		require.Zero(t, p.west.link.Stats().Duplicates)
	})

	t.Run("snapshot never completed before crash", func(t *testing.T) {
		t.Parallel()

		p := newPair(t, nil)

		p.post(t, 2, 100)
		p.published(t, 2)

		p.east.writer.hold()
		p.east.step(p.east.send(p.west, 3, 200))
		p.east.writer.waitBlocked()

		require.Equal(t, uint64(2), p.east.link.Stats().Released, "un-snapshotted tick must not release")

		// The tick is gone, and with it the messages: they never became durable, and by S1 they
		// never left the process either.
		p.east.crash()
		p.east.start()

		require.Equal(t, uint64(2), p.east.sentTo(p.west).Count, "the lost tick's posts are in the recovered state")

		// The same tick number now posts something else in the bumped stream epoch.
		p.post(t, 1, 300)
		p.settle(t)

		require.Equal(t, uint64(3), p.west.gotFrom(p.east).Count)
		require.Equal(t, uint64(3), p.inbox(t).LastSeq, "a message of the lost tick reached the broker")
	})
}

// TestSenderCrashAfterPublish is window W2: the broker has the message and the shard does not
// know it yet, or cleared it in memory before taking a snapshot.
func TestSenderCrashAfterPublish(t *testing.T) {
	t.Parallel()

	t.Run("before AckOutbox runs", func(t *testing.T) {
		t.Parallel()

		p := newPair(t, nil)

		p.post(t, 3, 100)
		p.published(t, 3)

		p.east.crash()
		p.east.start()

		require.Equal(t, 3, p.east.outbox(), "the message left the outbox without a snapshot after AckOutbox")

		p.settle(t)

		// Same broker IDs (original epoch 1 preserved on restored outbox entries), inside the
		// duplicate window: the broker dropped all three.
		stats := p.east.link.Stats()
		require.Equal(t, uint64(3), stats.Published)
		require.Equal(t, uint64(3), stats.Republished, "the republished messages did not carry the same IDs")
		require.Equal(t, uint64(3), p.inbox(t).LastSeq)
		require.Equal(t, uint64(3), p.west.gotFrom(p.east).Count)
	})

	t.Run("AckOutbox ran but no snapshot followed before crash", func(t *testing.T) {
		t.Parallel()

		p := newPair(t, nil)

		p.post(t, 3, 100)
		p.published(t, 3)

		p.east.writer.hold()
		p.east.step()

		require.Equal(t, uint64(3), p.east.link.Stats().AcksCommitted)
		require.Zero(t, p.east.outbox(), "AckOutbox removed the messages in memory")

		p.east.crash()
		p.east.start()

		require.Equal(t, 3, p.east.outbox(), "the snapshot predated AckOutbox, so the messages are owed again")

		p.settle(t)

		require.Equal(t, uint64(3), p.east.link.Stats().Republished)
		require.Equal(t, uint64(3), p.west.gotFrom(p.east).Count)
	})

	t.Run("snapshot after AckOutbox survives crash", func(t *testing.T) {
		t.Parallel()

		p := newPair(t, nil)

		p.post(t, 3, 100)
		p.published(t, 3)

		p.east.step()
		require.Zero(t, p.east.outbox())
		p.east.sync()

		p.east.crash()
		p.east.start()

		require.Zero(t, p.east.outbox(), "the snapshot after AckOutbox kept the empty outbox")

		p.settle(t)

		require.Zero(t, p.east.link.Stats().Published, "nothing was owed, so nothing is published again")
		require.Equal(t, uint64(3), p.west.gotFrom(p.east).Count)
	})
}

// TestEpochBumpAfterRollback verifies that rolling a sender back to an older snapshot and
// bumping StreamEpoch preserves original (epoch1, tick, seq) IDs on restored outbox entries
// (so they are still deduplicated) while giving newly posted messages at rerun tick numbers
// (epoch2, tick, seq) > receiver's mark so they are NOT dropped as duplicates.
func TestEpochBumpAfterRollback(t *testing.T) {
	t.Parallel()

	p := newPair(t, func(_, west *node) {
		west.tune = func(o *intershard.Options) { o.Duplicates = shortWindow }
	})

	// Epoch 1, tick t1: post M1 (N=1, Nonce=100). Snapshot at t1 holds M1 in east's outbox.
	t1 := p.post(t, 1, 100)
	p.published(t, 1)

	// Let west apply M1, without ticking east so snapshot at t1 still retains M1 in east's outbox.
	pump(t, func() bool { return p.west.gotFrom(p.east).Count == 1 && p.inbox(t).Msgs == 0 },
		"west to apply M1", p.west)

	// Epoch 1, tick t2: post M2 (N=2, Nonce=200). Snapshot at t2 is taken and west applies M2.
	t2 := p.post(t, 1, 200)
	require.Equal(t, t1+1, t2)

	pump(t, func() bool { return p.west.gotFrom(p.east).Count == 2 && p.inbox(t).Msgs == 0 },
		"west to apply M2", p.west)

	key := markKey(p.east.addr, p.east.history)
	require.Equal(t, world.OutboxID{Epoch: 1, Tick: t2, Seq: 0}, marks(t, p.west)[key])

	// Roll east back to snapshot t1 (dropping snapshot t2) and restart with bumped streamEpoch = 2.
	p.east.crash()
	require.True(t, p.east.store.rollbackTo(t1))
	p.east.start()

	require.Equal(t, t1, p.east.shard.TickNum())
	require.Equal(t, uint64(2), p.east.shard.StreamEpoch())

	// Restored outbox still holds M1 with its original epoch-1 OutboxID.
	restored := world.OutboxOf[East](p.east.shard)
	require.Len(t, restored, 1)
	require.Equal(t, world.OutboxID{Epoch: 1, Tick: t1, Seq: 0}, restored[0].ID)

	// Let east republish restored M1 and confirm west deduplicates it (not applied a second time).
	pump(t, func() bool { return p.east.outbox() == 0 && p.inbox(t).Msgs == 0 },
		"restored M1 to be republished and deduplicated", p.east, p.west)
	require.Equal(t, uint64(2), p.west.gotFrom(p.east).Count, "restored M1 must not apply twice")

	// Rerun tick t2 on east (in epoch 2) and post new message M3 (Nonce=300). Even though M3 has
	// the exact same Tick and Seq as M2, its Epoch=2 puts (2, t2, 0) strictly above west's mark
	// (1, t2, 0), so west MUST apply M3 rather than dropping it as a duplicate.
	// Note: because east rolled back, its next tick after settling M1 may be > t2; roll back a
	// fresh sub-check right at tick t2 explicitly to prove same-Tick/same-Seq delivery too.
	res := p.east.tick(p.east.send(p.west, 1, 300))
	p.east.sync()
	p.east.durable()

	postedM3 := world.OutboxOf[East](p.east.shard)
	require.Len(t, postedM3, 1)
	require.Equal(t, uint64(2), postedM3[0].ID.Epoch)
	require.Equal(t, res.Tick, postedM3[0].ID.Tick)

	pump(t, func() bool {
		return p.west.gotFrom(p.east).Count == 3 && p.east.outbox() == 0 && p.inbox(t).Msgs == 0
	}, "epoch-2 M3 to be applied", p.east, p.west)

	require.Equal(t, world.OutboxID{Epoch: 2, Tick: res.Tick, Seq: 0}, marks(t, p.west)[key])

	// Explicit same-(Tick, Seq) proof: roll east back to t1 again (epoch 3), immediately post at
	// exact tick t2 = t1+1 (BEFORE any idle ticks advance east's tick number past t2).
	p.east.crash()
	require.True(t, p.east.store.rollbackTo(t1))
	p.east.start()
	require.Equal(t, t1, p.east.shard.TickNum())
	require.Equal(t, uint64(3), p.east.shard.StreamEpoch())

	sameTickRes := p.east.tick(p.east.send(p.west, 1, 400))
	require.Equal(t, t2, sameTickRes.Tick, "rerun must land on the exact rolled-back tick number")
	p.east.sync()
	p.east.durable()

	pump(t, func() bool {
		return p.west.gotFrom(p.east).Count == 4 && p.east.outbox() == 0 && p.inbox(t).Msgs == 0
	}, "epoch-3 message at identical (Tick, Seq) to be applied", p.east, p.west)

	require.Equal(t, world.OutboxID{Epoch: 3, Tick: t2, Seq: 0}, marks(t, p.west)[key])
}

// storedAfterRepublish checks what the broker made of east's republish of three messages, after
// the third had been stored a second time by a third party, and returns how many messages west's
// stream has stored in all.
func storedAfterRepublish(t *testing.T, p *pair) uint64 {
	t.Helper()

	republished := p.east.link.Stats().Republished
	require.LessOrEqual(t, republished, uint64(1), "the broker called a forgotten ID a duplicate")

	stored := 7 - republished
	require.Equal(t, stored, p.inbox(t).LastSeq, "the broker did not store the repeats")

	return stored
}

// TestRepublishOutsideTheDuplicateWindow is W2 when the broker has forgotten the IDs: the
// repeats are stored, and the receiver's marks are all that stands between them and a system.
func TestRepublishOutsideTheDuplicateWindow(t *testing.T) {
	t.Parallel()

	short := func(_, west *node) {
		west.tune = func(o *intershard.Options) { o.Duplicates = shortWindow }
	}

	t.Run("the first copies are still in the stream", func(t *testing.T) {
		t.Parallel()

		p := newPair(t, short)

		p.post(t, 3, 100)
		p.published(t, 3)

		// A third party stores the last message again once the broker has forgotten its ID: the
		// stream now holds 1 2 3 3.
		p.repeat(t, p.last(t))

		p.east.crash()
		p.east.start()

		await(t, func() bool { return p.east.link.Stats().Published == 3 }, "the republish")

		stored := storedAfterRepublish(t, p)

		p.settle(t)

		stats := p.west.link.Stats()
		require.Equal(t, uint64(3), p.west.gotFrom(p.east).Count)
		require.Equal(t, uint64(3), stats.Applied)
		require.Equal(t, stored-3, stats.Duplicates)
	})

	t.Run("the first copies were applied and acknowledged", func(t *testing.T) {
		t.Parallel()

		p := newPair(t, short)

		p.post(t, 3, 100)
		p.published(t, 3)

		third := p.last(t)

		// West takes them, durably, and tells the broker. East is not ticked: it never learns.
		pump(t, func() bool { return p.inbox(t).Msgs == 0 && p.west.gotFrom(p.east).Count == 3 },
			"west to apply and acknowledge", p.west)

		p.repeat(t, third)

		p.east.crash()
		p.east.start()

		p.settle(t)

		// Nothing of the first copies is left at the broker, and still nothing is applied twice.
		stored := storedAfterRepublish(t, p)

		require.Equal(t, uint64(3), p.west.gotFrom(p.east).Count)
		require.Equal(t, stored-3, p.west.link.Stats().Duplicates)
		require.Equal(t, uint64(3), p.west.link.Stats().Applied)
	})
}

// receive ticks east normally and west without ever reporting durability, until west has
// applied n messages from east. It returns the tick in which west applied the last of them.
func (p *pair) receive(t *testing.T, n uint64) world.TickNum {
	t.Helper()

	deadline := time.Now().Add(waitLimit)

	for p.west.gotFrom(p.east).Count < n {
		require.False(t, time.Now().After(deadline), "west did not apply east's messages")

		p.east.step()
		p.west.tick()

		time.Sleep(200 * time.Microsecond)
	}

	return p.west.shard.TickNum()
}

// TestReceiverCrashBeforeDurable is window W3.
func TestReceiverCrashBeforeDurable(t *testing.T) {
	t.Parallel()

	p := newPair(t, nil)

	p.arrive(t, 3, 100)
	p.west.writer.hold()
	p.west.step()
	p.west.writer.waitBlocked()

	require.Equal(t, uint64(3), p.west.gotFrom(p.east).Count, "west's tick took the messages")
	require.Zero(t, p.west.link.Stats().BrokerAcks, "west acknowledged a message whose tick is not durable")
	require.Equal(t, uint64(3), p.inbox(t).Msgs)

	p.west.crash()
	p.west.start()

	require.Zero(t, p.west.gotFrom(p.east).Count, "the applying tick was lost with its uncompleted snapshot")

	p.settle(t)

	stats := p.west.link.Stats()
	require.Equal(t, uint64(3), stats.Applied, "the messages are applied once, in the history that survived")
	require.Zero(t, stats.Duplicates)
	require.Equal(t, uint64(3), p.west.gotFrom(p.east).Count)
}

// TestReceiverCrashAfterDurableBeforeAck is window W4.
func TestReceiverCrashAfterDurableBeforeAck(t *testing.T) {
	t.Parallel()

	t.Run("snapshot on the applying tick, duplicate-only recovery needs no new snapshot", func(t *testing.T) {
		t.Parallel()

		p := newPair(t, func(_, west *node) {
			// Disable periodic snapshots so recovery proves duplicate-only ticks ack without needing
			// a new snapshot.
			west.every = 0
		})

		p.post(t, 3, 100)
		applied := p.receive(t, 3)
		p.west.sync()

		// Snapshot is durable on disk. The host died before reporting Durable to the link, so the
		// broker was never told either.
		require.Zero(t, p.west.link.Stats().BrokerAcks)
		require.Equal(t, uint64(3), p.inbox(t).Msgs)

		p.west.crash()
		p.west.start()

		require.Equal(t, applied, p.west.restoredTick)
		require.Equal(t, uint64(3), p.west.gotFrom(p.east).Count)

		// West ticks without periodic snapshots: repeats have markTick <= durable so they ack
		// immediately without triggering a new snapshot.
		p.settle(t)

		stats := p.west.link.Stats()
		require.Zero(t, stats.Applied, "a redelivered message was applied again")
		require.Equal(t, uint64(3), stats.Duplicates)
		require.Equal(t, uint64(3), p.west.gotFrom(p.east).Count)
	})

	t.Run("later snapshot and duplicate window has passed", func(t *testing.T) {
		t.Parallel()

		p := newPair(t, func(_, west *node) {
			west.every = 4
			west.tune = func(o *intershard.Options) { o.Duplicates = shortWindow }
		})

		p.post(t, 3, 100)
		applied := p.receive(t, 3)

		// Run on until a snapshot has been taken after the application.
		for p.west.shard.TickNum() < applied+4 {
			p.west.tick()
		}

		p.west.sync()

		// The broker has forgotten the IDs, and proves it by storing the third message again.
		p.repeat(t, p.last(t))

		require.Zero(t, p.west.link.Stats().BrokerAcks)
		require.Equal(t, uint64(4), p.inbox(t).Msgs)

		p.west.crash()
		p.west.start()

		require.GreaterOrEqual(t, p.west.restoredTick, applied,
			"recovery was meant to start from a snapshot taken after the application")
		require.Equal(t, uint64(3), p.west.gotFrom(p.east).Count)

		p.settle(t)

		stats := p.west.link.Stats()
		require.Zero(t, stats.Applied, "a redelivered message was applied again")
		require.Equal(t, uint64(4), stats.Duplicates, "three redeliveries and the stored repeat")
		require.Equal(t, uint64(3), p.west.gotFrom(p.east).Count)
	})
}
