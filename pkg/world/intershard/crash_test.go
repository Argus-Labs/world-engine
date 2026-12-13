package intershard_test

import (
	"context"
	"testing"
	"time"

	"github.com/nats-io/nats.go/jetstream"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/pkg/world"
	"github.com/argus-labs/world-engine/pkg/world/intershard"
)

// The tests in this file are the crash windows of DESIGN.md, section 5, one at a time and at a
// chosen instant. East posts and west receives. West never posts, so its log holds no
// acknowledgement, and east's holds one only where a test says so.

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

	// One tick each, synced: the journals have opened the segment the next ticks go in. See
	// gate.waitBlocked.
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

// post makes east post count messages to west in a tick that is durable and reported.
func (p *pair) post(t *testing.T, count uint32, nonce uint64) {
	t.Helper()

	p.east.tick(p.east.send(p.west, count, nonce))
	p.east.sync()
	p.east.durable()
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

	ctx, cancel := context.WithTimeout(context.Background(), waitLimit)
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
//
// (A probe on another stream does not do: the broker forgets IDs on a timer of the stream, and
// an ID can outlive its window by up to another window.)
func (p *pair) repeat(t *testing.T, raw *jetstream.RawStreamMsg) {
	t.Helper()

	ctx, cancel := context.WithTimeout(context.Background(), waitLimit)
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
func (p *pair) arrive(t *testing.T, count uint32, nonce uint64) {
	t.Helper()

	p.post(t, count, nonce)
	await(t, func() bool { return p.west.link.Stats().Queued == int(count) }, "west's reader to queue the messages")
}

// TestSenderCrashBeforePublish is window W1.
func TestSenderCrashBeforePublish(t *testing.T) {
	t.Parallel()

	t.Run("durable and not yet handed to the link", func(t *testing.T) {
		t.Parallel()

		p := newPair(t, nil)

		p.east.tick(p.east.send(p.west, 3, 100))
		p.east.sync()

		// The journal has the tick. The host died before it told the link.
		require.Zero(t, p.east.link.Stats().Released)
		require.Zero(t, p.inbox(t).LastSeq, "a message was published before its tick was reported durable")

		p.east.crash(machineCrash)
		p.east.start()

		require.Equal(t, 3, p.east.outbox(), "the posted messages did not survive the crash")

		p.settle(t)

		require.Equal(t, uint64(3), p.west.gotFrom(p.east).Count)
		require.Equal(t, uint64(3), p.inbox(t).LastSeq, "each message reached the broker once")
		require.Zero(t, p.west.link.Stats().Duplicates)
	})

	t.Run("written and not synced, the process dies", func(t *testing.T) {
		t.Parallel()

		p := newPair(t, nil)

		p.east.storage.hold()
		p.east.step(p.east.send(p.west, 3, 100))
		p.east.storage.waitBlocked()

		require.Zero(t, p.east.link.Stats().Released)

		// The operating system keeps what the process wrote: the tick is in the log.
		p.east.crash(processCrash)
		p.east.start()

		require.Equal(t, 3, p.east.outbox())

		p.settle(t)

		require.Equal(t, uint64(3), p.west.gotFrom(p.east).Count)
		require.Equal(t, uint64(3), p.inbox(t).LastSeq)
	})

	t.Run("never synced, the machine dies", func(t *testing.T) {
		t.Parallel()

		p := newPair(t, nil)

		p.post(t, 2, 100)
		p.published(t, 2)

		p.east.storage.hold()
		p.east.step(p.east.send(p.west, 3, 200))
		p.east.storage.waitBlocked()

		// The tick is gone, and with it the messages: they never existed, and by S1 they never
		// left the process either.
		p.east.crash(machineCrash)
		p.east.start()

		require.Equal(t, uint64(2), p.east.sentTo(p.west).Count, "the lost tick's posts are in the recovered state")

		// The same tick number now posts something else. Its IDs are the lost tick's IDs.
		p.post(t, 1, 300)
		p.settle(t)

		require.Equal(t, uint64(3), p.west.gotFrom(p.east).Count)
		require.Equal(t, uint64(3), p.inbox(t).LastSeq, "a message of the lost tick reached the broker")
	})
}

// TestSenderCrashAfterPublish is window W2: the broker has the message and the shard does not
// know it yet, or knew it in a tick that the crash took back.
func TestSenderCrashAfterPublish(t *testing.T) {
	t.Parallel()

	t.Run("before the acknowledgement is admitted", func(t *testing.T) {
		t.Parallel()

		p := newPair(t, nil)

		p.post(t, 3, 100)
		p.published(t, 3)

		p.east.crash(machineCrash)
		p.east.start()

		require.Equal(t, 3, p.east.outbox(), "the message left the outbox without an acknowledgement")

		p.settle(t)

		// Same broker IDs, inside the duplicate window: the broker dropped all three.
		stats := p.east.link.Stats()
		require.Equal(t, uint64(3), stats.Published)
		require.Equal(t, uint64(3), stats.Republished, "the republished messages did not carry the same IDs")
		require.Equal(t, uint64(3), p.inbox(t).LastSeq)
		require.Equal(t, uint64(3), p.west.gotFrom(p.east).Count)
	})

	t.Run("the acknowledging tick is lost", func(t *testing.T) {
		t.Parallel()

		p := newPair(t, nil)

		p.post(t, 3, 100)
		p.published(t, 3)

		p.east.storage.hold()
		p.east.step()
		p.east.storage.waitBlocked()

		require.Equal(t, uint64(3), p.east.link.Stats().AcksCommitted)
		require.Zero(t, p.east.outbox(), "the acknowledgements committed")

		p.east.crash(machineCrash)
		p.east.start()

		require.Equal(t, 3, p.east.outbox(), "the acknowledging tick was lost, so the messages are owed again")

		p.settle(t)

		require.Equal(t, uint64(3), p.east.link.Stats().Republished)
		require.Equal(t, uint64(3), p.west.gotFrom(p.east).Count)
	})

	// This one recovers a log that holds acknowledgements: the journal logs them as it logs every
	// input, and the replay takes the same messages out of the outbox.
	t.Run("the acknowledging tick survives", func(t *testing.T) {
		t.Parallel()

		p := newPair(t, nil)

		p.post(t, 3, 100)
		p.published(t, 3)

		p.east.storage.hold()
		p.east.step()
		p.east.storage.waitBlocked()

		p.east.crash(processCrash)
		p.east.start()

		require.Zero(t, p.east.outbox(), "the acknowledgements were logged, and replay removes the same messages")

		p.settle(t)

		require.Zero(t, p.east.link.Stats().Published, "nothing was owed, so nothing is published again")
		require.Equal(t, uint64(3), p.west.gotFrom(p.east).Count)
	})
}

// storedAfterRepublish checks what the broker made of east's republish of three messages, after
// the third had been stored a second time by a third party, and returns how many messages west's
// stream has stored in all. The broker has forgotten the IDs of the first two and stores them
// again. The third it calls a duplicate while the short window since its repeat lasts, and stores
// a third time when the republish comes later than that: six messages or seven.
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

		p.east.crash(machineCrash)
		p.east.start()

		await(t, func() bool { return p.east.link.Stats().Published == 3 }, "the republish")

		// East's own republish: the broker has forgotten the first two IDs and stores them again.
		// It knows the third from a moment ago and calls it a duplicate, so the stream holds
		// 1 2 3 3 1 2; unless the machine is so busy that this window has passed too, and then it
		// stores the third again as well. Nothing depends on which.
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

		p.east.crash(machineCrash)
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

	t.Run("the applying tick is lost", func(t *testing.T) {
		t.Parallel()

		p := newPair(t, nil)

		p.arrive(t, 3, 100)
		p.west.storage.hold()
		p.west.step()
		p.west.storage.waitBlocked()

		require.Equal(t, uint64(3), p.west.gotFrom(p.east).Count, "west's tick took the messages")
		require.Zero(t, p.west.link.Stats().BrokerAcks, "west acknowledged a message whose tick is not durable")
		require.Equal(t, uint64(3), p.inbox(t).Msgs)

		p.west.crash(machineCrash)
		p.west.start()

		require.Zero(t, p.west.gotFrom(p.east).Count, "the applying ticks were lost")

		p.settle(t)

		stats := p.west.link.Stats()
		require.Equal(t, uint64(3), stats.Applied, "the messages are applied once, in the history that survived")
		require.Zero(t, stats.Duplicates)
		require.Equal(t, uint64(3), p.west.gotFrom(p.east).Count)
	})

	t.Run("the applying tick survives", func(t *testing.T) {
		t.Parallel()

		p := newPair(t, nil)

		p.arrive(t, 3, 100)
		p.west.storage.hold()
		p.west.step()
		p.west.storage.waitBlocked()

		require.Equal(t, uint64(3), p.west.gotFrom(p.east).Count)
		require.Zero(t, p.west.link.Stats().BrokerAcks)

		// The record of the applying tick was written before the sync that never returned.
		p.west.crash(processCrash)
		p.west.start()

		require.Equal(t, uint64(3), p.west.gotFrom(p.east).Count, "the applying ticks were in the log")

		p.settle(t)

		stats := p.west.link.Stats()
		require.Zero(t, stats.Applied, "a redelivered message was applied again")
		require.Equal(t, uint64(3), stats.Duplicates)
		require.Equal(t, uint64(3), p.west.gotFrom(p.east).Count)
	})
}

// TestReceiverCrashAfterDurableBeforeAck is window W4.
func TestReceiverCrashAfterDurableBeforeAck(t *testing.T) {
	t.Parallel()

	t.Run("recovery replays the applying tick", func(t *testing.T) {
		t.Parallel()

		// West takes no snapshot: on a loaded machine the messages can take as many ticks to
		// arrive as the default interval, and a snapshot of the applying tick leaves recovery
		// nothing to replay.
		p := newPair(t, func(_, west *node) { west.every = 1 << 40 })

		p.post(t, 3, 100)
		applied := p.receive(t, 3)
		p.west.sync()

		// Durable in the journal. The host died before it told the link, so the broker was not
		// told either.
		require.Zero(t, p.west.link.Stats().BrokerAcks)
		require.Equal(t, uint64(3), p.inbox(t).Msgs)

		p.west.crash(machineCrash)
		p.west.start()

		require.Less(t, p.west.recovery.Snapshot, applied, "recovery was meant to replay the applying tick")
		require.Equal(t, uint64(3), p.west.gotFrom(p.east).Count)

		p.settle(t)

		stats := p.west.link.Stats()
		require.Zero(t, stats.Applied, "a redelivered message was applied again")
		require.Equal(t, uint64(3), stats.Duplicates)
		require.Equal(t, uint64(3), p.west.gotFrom(p.east).Count)
	})

	t.Run("recovery starts from a later snapshot, and the duplicate window has passed", func(t *testing.T) {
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

		p.west.crash(machineCrash)
		p.west.start()

		require.GreaterOrEqual(t, p.west.recovery.Snapshot, applied,
			"recovery was meant to start from a snapshot taken after the application")
		require.Equal(t, uint64(3), p.west.gotFrom(p.east).Count)

		p.settle(t)

		stats := p.west.link.Stats()
		require.Zero(t, stats.Applied, "a redelivered message was applied again")
		require.Equal(t, uint64(4), stats.Duplicates, "three redeliveries and the stored repeat")
		require.Equal(t, uint64(3), p.west.gotFrom(p.east).Count)
	})
}
