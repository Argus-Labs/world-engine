package intershard_test

import (
	"bytes"
	"context"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/argus-labs/world-engine/world"
	"github.com/argus-labs/world-engine/world/intershard"
)

// TestRetryDropRacingClose verifies that Retry and Drop cannot launch a publisher goroutine once
// Link.Close has entered shutdown (deterministically while Close is held inside wg.Wait, as well
// as concurrently under -race).
func TestRetryDropRacingClose(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name string
		call func(*intershard.Link, world.Address) error
	}{
		{"retry", func(l *intershard.Link, to world.Address) error { return l.Retry(to) }},
		{"drop", func(l *intershard.Link, to world.Address) error { return l.Drop(to) }},
	} {
		t.Run("deterministic_"+tc.name, func(t *testing.T) {
			t.Parallel()

			p := blobPair(t, nil)

			p.sendBlob(t, 1, smallPayload)
			p.east.sync()
			p.east.durable()

			await(t, func() bool { return len(p.east.link.Parked()) == 1 }, "destination to park")

			var launched atomic.Int32

			p.east.link.SpyLaunch(func() { launched.Add(1) })

			release := p.east.link.HoldClose()
			defer release()

			closeDone := make(chan error, 1)

			go func() {
				closeDone <- p.east.link.Close(t.Context())
			}()

			// AcksDone closes strictly after stopWork marks the sender closed, while HoldClose
			// keeps Close parked inside l.wg.Wait().
			<-p.east.link.AcksDone()

			callErr := tc.call(p.east.link, p.west.addr)
			launchedDuringClose := launched.Load()

			// Join the in-flight Close before asserting so a failing check cannot return while
			// Close is still running and cause t.Cleanup's second Close to panic.
			release()

			closeErr := <-closeDone

			require.NoError(t, callErr)
			require.Zero(t, launchedDuringClose, "%s must not launch a publisher during Close", tc.name)
			require.NoError(t, closeErr)
			require.Zero(t, launched.Load(), "%s must not launch a publisher after Close", tc.name)
		})
	}

	t.Run("concurrent_race", func(t *testing.T) {
		t.Parallel()

		const rounds = 4

		for round := range rounds {
			p := blobPair(t, nil)

			p.sendBlob(t, 1, smallPayload)
			p.east.sync()
			p.east.durable()

			await(t, func() bool { return len(p.east.link.Parked()) == 1 }, "destination to park")

			var wg sync.WaitGroup

			ready := make(chan struct{})

			wg.Go(func() {
				<-ready

				if round%2 == 0 {
					_ = p.east.link.Retry(p.west.addr)
				} else {
					_ = p.east.link.Drop(p.west.addr)
				}
			})

			wg.Go(func() {
				<-ready

				_ = p.east.link.Close(t.Context())
			})

			close(ready)
			wg.Wait()
		}
	})
}

// TestOrderCompactsWhileOneDestinationStalls verifies that a single unreachable destination pinning
// the oldest outbox entry cannot make Link.order grow without bound while healthy traffic flows.
func TestOrderCompactsWhileOneDestinationStalls(t *testing.T) {
	t.Parallel()

	p := newPair(t, nil)
	stuck := newNode(t, p.b, "world.offline", mail{west: true})

	// One message to an offline destination stays in unacked at index 0 of l.order.
	stuckTick := p.east.step(p.east.send(stuck, 1, 1)).Tick

	// Send well over twice the 1024-entry compaction threshold to the healthy peer.
	const healthyBatches = 25

	const perBatch = 100

	for batch := range healthyBatches {
		p.east.step(p.east.send(p.west, perBatch, uint64(1000+batch*perBatch)))
		p.east.sync()
		p.east.durable()
		pump(t, func() bool {
			return p.west.gotFrom(p.east).Count == uint64((batch+1)*perBatch) && p.east.outbox() == 1
		}, "healthy batch to settle", p.east, p.west)
	}

	stats := p.east.link.Stats()
	require.Equal(t, 1, stats.OutboxDepth)
	require.Equal(t, stuckTick, stats.OutboxOldest)
	require.LessOrEqual(t, p.east.link.OrderLen(), 1024, "l.order grew past the compaction ceiling")
}

// TestOversizedDeadLetterDetailDoesNotFreezeInbox verifies that an untrusted envelope carrying a
// huge type name (exceeding NATS header limits if copied verbatim) is truncated, dead-lettered,
// and does not wedge subsequent valid messages.
func TestOversizedDeadLetterDetailDoesNotFreezeInbox(t *testing.T) {
	t.Parallel()

	p := newPair(t, nil)
	g := newGhost(t, p.js, p.west)

	hugeType := "bogus." + strings.Repeat("X", 8192)
	g.send(1, hugeType, nil)

	// A valid message right behind the poison pill must flow through.
	p.post(t, 1, 42)
	pump(t, func() bool { return p.west.gotFrom(p.east).Count == 1 && p.inbox(t).Msgs == 0 },
		"valid message after oversized dead-letter detail", p.east, p.west)

	raw := deadMessages(t, p.js, p.west)
	require.Len(t, raw, 1)
	require.Equal(t, string(intershard.DeadUnknownType), raw[0].Header.Get(intershard.HeaderDeadReason))
	require.LessOrEqual(t, len(raw[0].Header.Get(intershard.HeaderDeadDetail)), 2048)
}

// TestCloseBoundsInFlightDeadLetterWhenBrokerDown verifies that Close waits on an in-flight
// dead-letter publish until ctx expires, unblocks promptly when ctx ends, and returns ctx.Err().
func TestCloseBoundsInFlightDeadLetterWhenBrokerDown(t *testing.T) {
	t.Parallel()

	p := newPair(t, func(_, west *node) {
		west.mail.deaf = true
		west.tune = func(o *intershard.Options) {
			o.PublishTimeout = 150 * time.Millisecond
			o.RetryMin = 5 * time.Millisecond
			o.RetryMax = 20 * time.Millisecond
		}
	})

	p.arrive(t, 2, 100)
	p.west.tick()
	p.west.sync()

	// Stop the broker before Durable hands the unhandled deliveries to the acknowledger so bury()
	// is actively retrying against an unreachable broker when Close begins.
	p.b.stop()
	p.west.durable()

	const closeTimeout = 350 * time.Millisecond

	start := time.Now()

	closeCtx, cancel := context.WithTimeout(t.Context(), closeTimeout)
	defer cancel()

	err := p.west.link.Close(closeCtx)
	took := time.Since(start)

	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.GreaterOrEqual(t, took, closeTimeout-50*time.Millisecond, "Close cut drain short before ctx expired")
	require.Less(t, took, 2*time.Second, "Close did not unblock promptly after ctx expired")
}

// TestCloseDrainsDeadLettersWhenBrokerRecoversWithinCtx verifies that Close keeps draining
// dead-letter publishes past PublishTimeout while ctx remains live, publishing them cleanly when
// the broker recovers inside ctx.
func TestCloseDrainsDeadLettersWhenBrokerRecoversWithinCtx(t *testing.T) {
	t.Parallel()

	p := newPair(t, func(_, west *node) {
		west.mail.deaf = true
		west.tune = func(o *intershard.Options) {
			o.PublishTimeout = 150 * time.Millisecond
			o.RetryMin = 5 * time.Millisecond
			o.RetryMax = 20 * time.Millisecond
		}
	})

	p.arrive(t, 2, 100)
	p.west.tick()
	p.west.sync()

	p.b.stop()
	p.west.durable()

	back := make(chan struct{})

	go func() {
		defer close(back)

		time.Sleep(450 * time.Millisecond)
		p.b.run()
	}()

	closeCtx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	err := p.west.link.Close(closeCtx)

	<-back

	require.NoError(t, err)

	p.west.stop()
	p.west.start()

	pump(t, func() bool { return p.inbox(t).Msgs == 0 }, "west's inbox to drain after restart", p.east, p.west)

	require.Equal(t, []intershard.DeadReason{intershard.DeadUnhandled, intershard.DeadUnhandled},
		deadLetters(t, p.js, p.west))
}

// TestFailedRecoveredDoesNotLeakMetricsRegistration verifies that a Link whose Recovered call
// fails leaves no callback registered on its MeterProvider.
func TestFailedRecoveredDoesNotLeakMetricsRegistration(t *testing.T) {
	t.Parallel()

	b := startBroker(t)
	nc := b.connect(t)
	t.Cleanup(nc.Close)

	n := newNode(t, b, "world.east", mail{}).start()

	reader := sdkmetric.NewManualReader()
	provider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))

	t.Cleanup(func() { _ = provider.Shutdown(context.Background()) })

	l, err := intershard.New(intershard.Options{
		Address: "world.east", Conn: nc, Catalog: n.catalog, Meter: provider.Meter(intershard.MeterName),
	})
	require.NoError(t, err)

	// History 0 is refused before metrics are registered; no Close is required to avoid leaking.
	require.ErrorIs(t, l.Recovered(n.shard, 0, 0), intershard.ErrHistory)

	var rm metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(t.Context(), &rm))
	require.Empty(t, rm.ScopeMetrics)
}

// TestOptionsRejectsNegativeValues verifies that negative configuration values (other than
// DeadMaxBytes < 0, which explicitly means unlimited) are rejected rather than silently defaulted.
func TestOptionsRejectsNegativeValues(t *testing.T) {
	t.Parallel()

	b := startBroker(t)
	nc := b.connect(t)
	t.Cleanup(nc.Close)

	n := newNode(t, b, "world.east", mail{}).start()

	base := func() intershard.Options {
		return intershard.Options{Address: "world.east", Conn: nc, Catalog: n.catalog}
	}

	cases := []struct {
		name string
		edit func(*intershard.Options)
	}{
		{"negative TickRate", func(o *intershard.Options) { o.TickRate = -1 }},
		{"excessive TickRate", func(o *intershard.Options) { o.TickRate = world.MaxTickRate + 1 }},
		{"negative MaxInboundPerTick", func(o *intershard.Options) { o.MaxInboundPerTick = -1 }},
		{"negative MaxAcksPerTick", func(o *intershard.Options) { o.MaxAcksPerTick = -1 }},
		{"negative QueueSize", func(o *intershard.Options) { o.QueueSize = -1 }},
		{"negative MaxAckPending", func(o *intershard.Options) { o.MaxAckPending = -1 }},
		{"negative Replicas", func(o *intershard.Options) { o.Replicas = -1 }},
		{"negative MaxBytes", func(o *intershard.Options) { o.MaxBytes = -1 }},
		{"negative PublishTimeout", func(o *intershard.Options) { o.PublishTimeout = -time.Second }},
		{"negative RetryMin", func(o *intershard.Options) { o.RetryMin = -time.Millisecond }},
		{"negative RetryMax", func(o *intershard.Options) { o.RetryMax = -time.Millisecond }},
		{"negative FetchWait", func(o *intershard.Options) { o.FetchWait = -time.Millisecond }},
		{"negative AckWait", func(o *intershard.Options) { o.AckWait = -time.Second }},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			opts := base()
			tc.edit(&opts)
			_, err := intershard.New(opts)
			require.ErrorIs(t, err, intershard.ErrOptions)
		})
	}

	// DeadMaxBytes < 0 is explicitly documented as unlimited and must remain accepted.
	opts := base()
	opts.DeadMaxBytes = -1
	l, err := intershard.New(opts)
	require.NoError(t, err)
	require.NoError(t, l.Close(t.Context()))
}

// syncBuffer is a goroutine-safe [bytes.Buffer] for capturing link logs under -race.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()

	return b.buf.String()
}

// TestBodylessDeadLetterRefusedForGoodIsDroppedWithoutCountingAsPublished verifies that when the
// broker refuses even the bodyless fallback dead letter for good, the link drops it without
// wedging the inbox, logs the drop explicitly, and does not count or log it as published.
func TestBodylessDeadLetterRefusedForGoodIsDroppedWithoutCountingAsPublished(t *testing.T) {
	t.Parallel()

	const tinyPayload = 2048

	b := startBrokerWith(t, tinyPayload)
	js := b.admin(t)

	var logs syncBuffer

	west := newNode(t, b, "world.west", mail{west: true})
	west.tune = func(o *intershard.Options) {
		o.Log = zerolog.New(&logs)
	}
	west.start()
	await(t, func() bool { return west.link.Stats().Sessions > 0 }, "west's first session")

	g := newGhost(t, js, west)
	// Fits max_payload on the inbox stream, but even its bodyless dead letter exceeds max_payload.
	g.send(1, "mail."+strings.Repeat("X", 1900), nil)
	g.send(2, "mail.East", g.east(1))

	drained(t, js, west)

	require.Empty(t, deadMessages(t, js, west), "broker refused even the bodyless dead letter")
	require.Zero(t, west.link.Stats().DeadLetters, "dropped dead letter must not be counted as published")

	logged := logs.String()
	require.Contains(t, logged, "refused for good by the broker even without its body; dropping it")
	require.NotContains(t, logged, "a message from another shard was dead-lettered")

	got, _ := west.ledger().Got.Get(string(g.addr))
	require.Equal(t, uint64(1), got.Count, "valid message behind dropped dead letter must still be applied")
}
