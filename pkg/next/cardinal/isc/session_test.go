package isc_test

import (
	"context"
	"math/rand/v2"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/pkg/next/cardinal"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/isc"
)

// traffic steps both nodes for a number of ticks, each posting to the other now and then.
func traffic(r *rand.Rand, nonce *uint64, ticks int, a, b *node) {
	post := func(from, to *node) []cardinal.Input {
		if r.IntN(3) != 0 {
			return nil
		}

		count := 1 + r.Uint32N(3)
		in := from.send(to, count, *nonce)
		*nonce += uint64(count)

		return []cardinal.Input{in}
	}

	for range ticks {
		a.step(post(a, b)...)
		b.step(post(b, a)...)

		// Pacing only: see TestTwoShardsExchange.
		time.Sleep(50 * time.Microsecond)
	}
}

// TestBrokerRestart is window W5: the broker is stopped and started again, several times,
// while two shards post to each other. Publishes, deliveries and acknowledgements in flight
// are lost; no message is, and none is applied twice.
func TestBrokerRestart(t *testing.T) {
	t.Parallel()

	b := startBroker(t)
	js := b.admin(t)

	east := newNode(t, b, "world.east", mail{}).start()
	west := newNode(t, b, "world.west", mail{west: true}).start()

	r := rand.New(rand.NewPCG(5, 5))
	nonce := uint64(1)

	for range 4 {
		traffic(r, &nonce, 150, east, west)
		b.restart()
	}

	traffic(r, &nonce, 150, east, west)

	pump(t, func() bool { return settled(t, js, east, west) && settled(t, js, west, east) },
		"both directions to drain after the restarts", east, west)

	requireCorrespondence(t, east, west)
	requireCorrespondence(t, west, east)

	require.Greater(t, east.sentTo(west).Count, uint64(100))
	require.Greater(t, east.link.Stats().Sessions+west.link.Stats().Sessions, uint64(2),
		"no reader noticed that the broker had gone")

	t.Logf("east %+v", east.link.Stats())
	t.Logf("west %+v", west.link.Stats())
}

// TestTicksGoOnWhileTheBrokerIsDown takes the broker away and keeps both shards ticking and
// posting. No tick waits for it: what is posted stays in the outboxes, and goes when the broker
// is back.
func TestTicksGoOnWhileTheBrokerIsDown(t *testing.T) {
	t.Parallel()

	b := startBroker(t)
	js := b.admin(t)

	east := newNode(t, b, "world.east", mail{}).start()
	west := newNode(t, b, "world.west", mail{west: true}).start()

	r := rand.New(rand.NewPCG(8, 8))
	nonce := uint64(1)

	traffic(r, &nonce, 50, east, west)

	b.stop()

	begin := time.Now()

	traffic(r, &nonce, 300, east, west)

	// A publish to a broker that is away takes the link a second here, which is its timeout for
	// one attempt. Six hundred ticks that each waited for one would take ten minutes.
	require.Less(t, time.Since(begin), 20*time.Second, "the ticks waited for the broker")
	require.Positive(t, east.outbox(), "what east posted while the broker was away is not in its outbox")
	require.Positive(t, west.outbox(), "what west posted while the broker was away is not in its outbox")

	b.run()

	pump(t, func() bool { return settled(t, js, east, west) && settled(t, js, west, east) },
		"both directions to drain once the broker is back", east, west)

	requireCorrespondence(t, east, west)
	requireCorrespondence(t, west, east)

	require.Greater(t, east.sentTo(west).Count, uint64(100))
	require.Greater(t, west.sentTo(east).Count, uint64(100))
}

// TestReaderStartsOverWhenItsConsumerIsDeleted is window W7: something takes the link's
// consumer away in the middle of a run.
func TestReaderStartsOverWhenItsConsumerIsDeleted(t *testing.T) {
	t.Parallel()

	p := newPair(t, nil)

	r := rand.New(rand.NewPCG(6, 6))
	nonce := uint64(1)

	ctx, cancel := context.WithTimeout(context.Background(), waitLimit)
	defer cancel()

	stream, err := p.js.Stream(ctx, inboxStream(p.west.addr))
	require.NoError(t, err)

	for range 3 {
		traffic(r, &nonce, 100, p.east, p.west)

		// A session counts from its start, and makes its consumer a few calls to the broker
		// later. Only the link deletes the consumer otherwise, and only to start a session, so
		// one that is there is the running session's.
		await(t, func() bool {
			_, err := stream.Consumer(ctx, isc.ConsumerName)

			return err == nil
		}, "west's reader to have its consumer")

		sessions := p.west.link.Stats().Sessions

		require.NoError(t, stream.DeleteConsumer(ctx, isc.ConsumerName))
		pump(t, func() bool { return p.west.link.Stats().Sessions > sessions }, "west's reader to start over",
			p.east, p.west)
	}

	p.settle(t)
	require.Greater(t, p.east.sentTo(p.west).Count, uint64(100))
}

// TestRedeliveryMakesTheReaderStartOver is window W7 again: the broker runs out of patience with
// a message whose acknowledgement is held back, and delivers it a second time, behind newer
// ones. The reader must not take that for the stream's order.
func TestRedeliveryMakesTheReaderStartOver(t *testing.T) {
	t.Parallel()

	p := newPair(t, func(_, west *node) {
		west.tune = func(o *isc.Options) { o.AckWait = 150 * time.Millisecond }
	})

	// West applies and never becomes durable, so it acknowledges nothing.
	p.west.storage.hold()

	r := rand.New(rand.NewPCG(7, 7))
	nonce := uint64(1)

	sessions := p.west.link.Stats().Sessions

	deadline := time.Now().Add(waitLimit)
	for p.west.link.Stats().Sessions < sessions+3 {
		require.False(t, time.Now().After(deadline), "the broker never redelivered")
		traffic(r, &nonce, 20, p.east, p.west)
	}

	require.Zero(t, p.west.link.Stats().BrokerAcks)

	p.west.storage.release()
	p.settle(t)

	stats := p.west.link.Stats()
	require.Positive(t, stats.Duplicates, "the redelivered messages were not recognised")
	require.Equal(t, p.east.sentTo(p.west).Count, stats.Applied)
}

// TestStaleDeliveriesAreDropped puts a delivery of an ended session in front of the tick loop.
func TestStaleDeliveriesAreDropped(t *testing.T) {
	t.Parallel()

	p := newPair(t, nil)

	p.arrive(t, 2, 100)

	// The session ends while the two are queued: where they stand in the stream is not known
	// any more.
	p.west.link.EndSession()

	res := p.west.step()

	require.Empty(t, res.Replies, "a delivery of an ended session was admitted")
	require.Equal(t, uint64(2), p.west.link.Stats().Stale)
	require.Zero(t, p.west.gotFrom(p.east).Count)
	require.Equal(t, uint64(2), p.inbox(t).Msgs, "a dropped delivery was acknowledged")
}

// TestBatchOfATickThatNeverCommittedIsOfferedAgain covers a halt: Admit, and then no Committed.
func TestBatchOfATickThatNeverCommittedIsOfferedAgain(t *testing.T) {
	t.Parallel()

	p := newPair(t, nil)

	// East has five acknowledgements to admit, and west five messages.
	p.post(t, 5, 100)
	p.published(t, 5)

	// The link uses the bodies of its acknowledgements again, so what they name is read before
	// the next Admit.
	named := func(inputs []cardinal.Input) []cardinal.OutboxID {
		ids := make([]cardinal.OutboxID, len(inputs))

		for i, in := range inputs {
			ack, ok := in.Body.(*cardinal.OutboxAck)
			require.True(t, ok, "input %d is a %T", i, in.Body)
			require.Equal(t, cardinal.HostIdentity, in.Sender)

			ids[i] = ack.ID
		}

		return ids
	}

	acks := named(p.east.link.Admit(nil))
	require.Len(t, acks, 5)
	require.True(t, slices.IsSortedFunc(acks, cardinal.OutboxID.Compare), "not in ID order: %v", acks)
	require.Equal(t, acks, named(p.east.link.Admit(nil)),
		"the acknowledgements of the lost tick were not offered again")

	await(t, func() bool { return p.west.link.Stats().Queued == 5 }, "west's reader to queue all five")

	first := append([]cardinal.Input(nil), p.west.link.Admit(nil)...)
	again := p.west.link.Admit(nil)

	require.Len(t, first, 11, "five commands, five signals and the tick's Batch")
	require.Equal(t, first, again, "the deliveries of the lost tick were not offered again, in order")

	// The tick loop goes on from there as if the lost Admit had not been.
	p.settle(t)

	require.Equal(t, uint64(5), p.west.link.Stats().Applied)
	require.Zero(t, p.west.link.Stats().Duplicates)
}

// TestInboundBudget bounds what one tick takes, and keeps the order across ticks.
func TestInboundBudget(t *testing.T) {
	t.Parallel()

	p := newPair(t, func(_, west *node) {
		west.tune = func(o *isc.Options) { o.MaxInboundPerTick = 2 }
	})

	p.arrive(t, 5, 100)

	for _, want := range []int{5, 5, 3, 0} {
		res := p.west.step()
		require.Len(t, res.Replies, want, "a command and a signal for each message taken, and a Batch")
	}

	p.settle(t)
}
