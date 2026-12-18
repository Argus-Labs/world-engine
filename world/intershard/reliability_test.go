package intershard_test

import (
	"bytes"
	"context"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/argus-labs/world-engine/world"
	"github.com/argus-labs/world-engine/world/intershard"
	"github.com/argus-labs/world-engine/world/snapshot"
	"github.com/argus-labs/world-engine/world/wire"
)

// TestSendLiveIsolation verifies invariant L1: SendLive publishes immediately on Committed
// without waiting for a snapshot, delivers at most once without touching Inbox.Marks or
// InputItem.Durable / msgIDs, and never causes unreleased durable posts behind it to be dropped.
func TestSendLiveIsolation(t *testing.T) {
	t.Parallel()

	p := newPair(t, func(_, west *node) {
		west.every = 0
	})

	// Hold east's snapshot writer and post 2 durable messages: they stay unreleased in waiting.
	p.east.writer.hold()
	p.east.step(p.east.send(p.west, 2, 100))
	p.east.writer.waitBlocked()

	require.Zero(t, p.east.link.Stats().Released)
	require.Zero(t, p.inbox(t).Msgs)

	// While durable messages are still unreleased, send 3 live messages from east to west.
	p.east.step(p.east.sendLive(p.west, 3, 500))
	require.Equal(t, uint64(3), p.east.link.Stats().LiveSent)

	// Drive west explicitly until all 3 live messages are applied, inspecting InputItem.Durable,
	// msgIDs, and SnapshotNeeded on every tick.
	deadline := time.Now().Add(waitLimit)

	for p.west.liveGotFrom(p.east).Count < 3 {
		require.False(t, time.Now().After(deadline), "west did not apply all 3 live messages")

		items, msgIDs := p.west.link.Admit(nil)
		require.Empty(t, msgIDs, "live arrivals must not appear in msgIDs")

		for _, item := range items {
			require.False(t, item.Durable, "live arrivals must not set InputItem.Durable")
		}

		res, err := p.west.shard.Tick(items...)
		require.NoError(t, err)
		require.False(t, res.SnapshotNeeded, "live-only tick must not require a snapshot")

		acked := p.west.link.Committed(&res, res.Replies)
		require.Empty(t, acked)

		time.Sleep(200 * time.Microsecond)
	}

	require.Equal(t, uint64(3), p.east.liveSentTo(p.west).Count)
	require.Equal(t, uint64(3), p.west.liveGotFrom(p.east).Count)
	require.Equal(t, uint64(3), p.west.link.Stats().LiveApplied)
	require.Empty(t, marks(t, p.west), "live messages must never advance Inbox.Marks")
	require.Zero(t, p.inbox(t).Msgs, "live messages must never enter JetStream")

	// Release east's durable gate: the 2 durable messages that sat unreleased behind the live
	// sends arrive and apply cleanly (never dropped as duplicates).
	p.east.writer.release()
	p.settle(t)

	require.Equal(t, uint64(2), p.west.gotFrom(p.east).Count)
	require.Zero(t, p.west.link.Stats().Duplicates)
	require.Equal(t, uint64(3), p.east.liveSentTo(p.west).Count)
	require.Equal(t, uint64(3), p.west.liveGotFrom(p.east).Count)
}

// TestFlushDrainsOutboundAndInboundAcks verifies that Flush drains released durable outbound
// messages and pending inbound broker acknowledgements cleanly, does not block on parked
// destinations, and respects ctx deadlines when the broker is unreachable.
func TestFlushDrainsOutboundAndInboundAcks(t *testing.T) {
	t.Parallel()

	t.Run("drains outbound posts and inbound acks", func(t *testing.T) {
		t.Parallel()

		p := newPair(t, nil)

		p.post(t, 5, 100)

		flushCtx, cancel := context.WithTimeout(t.Context(), waitLimit)
		defer cancel()

		require.NoError(t, p.east.link.Flush(flushCtx))
		require.Equal(t, uint64(5), p.east.link.Stats().Published)
		require.Equal(t, uint64(5), p.inbox(t).Msgs)

		await(t, func() bool { return p.west.link.Stats().Queued == 5 }, "west to queue all 5")

		p.west.tick()
		p.west.sync()
		p.west.durable()

		require.NoError(t, p.west.link.Flush(flushCtx))
		require.Equal(t, uint64(5), p.west.link.Stats().BrokerAcks)
		require.Zero(t, p.inbox(t).Msgs)
	})

	t.Run("does not block on parked destination", func(t *testing.T) {
		t.Parallel()

		p := blobPair(t, nil)
		p.sendBlob(t, 1, 2*smallPayload)
		p.east.sync()
		p.east.durable()

		await(t, func() bool { return p.east.link.Stats().Parked == 1 }, "destination to park")

		flushCtx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
		defer cancel()

		require.NoError(t, p.east.link.Flush(flushCtx))
	})

	t.Run("respects deadline when broker is down", func(t *testing.T) {
		t.Parallel()

		p := newPair(t, func(east, _ *node) {
			east.tune = func(o *intershard.Options) {
				o.PublishTimeout = 100 * time.Millisecond
				o.RetryMin = 5 * time.Millisecond
				o.RetryMax = 20 * time.Millisecond
			}
		})

		p.east.tick(p.east.send(p.west, 2, 100))
		p.east.sync()

		p.b.stop()
		p.east.durable()

		flushCtx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
		defer cancel()

		err := p.east.link.Flush(flushCtx)
		require.ErrorIs(t, err, context.DeadlineExceeded)
	})
}

// TestDiskSnapshotIntegration exercises Link end-to-end with real on-disk snapshot.Writer,
// snapshot.Latest, snapshot.RecordHalt, and snapshot.CheckHalt across a panic halt and restart.
func TestDiskSnapshotIntegration(t *testing.T) {
	t.Parallel()

	b := startBroker(t)
	js := b.admin(t)

	eastDir := t.TempDir()
	westDir := t.TempDir()

	type diskShard struct {
		dir         string
		addr        world.Address
		history     uint64
		streamEpoch uint64
		mail        mail
		sim         *world.World
		cat         *wire.Catalog
		writer      *snapshot.Writer
		nc          *nats.Conn
		link        *intershard.Link
	}

	boot := func(s *diskShard) {
		var err error

		s.sim, err = world.New(newMailGame(s.mail))
		require.NoError(t, err)

		s.cat, err = wire.ReflectCatalog(s.sim.Schema())
		require.NoError(t, err)
		require.NoError(t, s.sim.BindCodecs(s.cat.Codecs()))

		var (
			durable  world.TickNum
			poisoned []string
		)

		if file, snapErr := snapshot.Latest(s.dir); snapErr == nil {
			dec, decErr := snapshot.Decode(file.Data, s.cat)
			require.NoError(t, decErr)
			require.NoError(t, s.sim.Load(dec))

			durable = file.Tick

			rec, halted, checkErr := snapshot.CheckHalt(s.dir, durable, snapshot.MaxHaltsPerSnapshot)
			require.NoError(t, checkErr)

			if halted {
				poisoned = rec.LinkMsgIDs
			}
		}

		s.streamEpoch++
		s.sim.SetStreamEpoch(s.streamEpoch)

		s.nc = b.connect(t)
		s.link, err = intershard.New(intershard.Options{
			Address:        s.addr,
			Conn:           s.nc,
			Catalog:        s.cat,
			Log:            zerolog.New(zerolog.NewTestWriter(t)).Level(zerolog.Disabled),
			RetryMin:       2 * time.Millisecond,
			RetryMax:       50 * time.Millisecond,
			FetchWait:      200 * time.Millisecond,
			PublishTimeout: time.Second,
		})
		require.NoError(t, err)
		require.NoError(t, s.link.Recovered(s.sim, s.history, durable, poisoned))

		s.writer, err = snapshot.NewWriter(snapshot.WriterOptions{Dir: s.dir})
		require.NoError(t, err)
	}

	teardown := func(s *diskShard, flush bool) {
		ctx, cancel := context.WithTimeout(t.Context(), waitLimit)
		defer cancel()

		if flush {
			require.NoError(t, s.writer.Close())

			if dt, ok := s.writer.DurableTick(); ok {
				s.link.Durable(dt)
			}

			require.NoError(t, s.link.Flush(ctx))
			require.NoError(t, s.link.Close(ctx))
		} else {
			require.NoError(t, s.link.Kill(ctx))
			_ = s.writer.Close()
		}

		_ = s.sim.Close()
		s.nc.Close()
	}

	stepDisk := func(s *diskShard, host ...world.InputItem) error {
		inputs, msgIDs := s.link.Admit(append([]world.InputItem(nil), host...))

		res, err := s.sim.Tick(inputs...)
		if err != nil {
			durable, _ := s.writer.DurableTick()
			_, recErr := snapshot.RecordHalt(s.dir, snapshot.HaltRecord{
				SnapshotTick: durable,
				FatalTick:    s.sim.TickNum() + 1,
				LinkMsgIDs:   msgIDs,
				Panic:        err.Error(),
			})
			require.NoError(t, recErr)

			return err
		}

		if acked := s.link.Committed(&res, res.Replies[len(host):]); len(acked) > 0 {
			s.sim.AckOutbox(acked...)
		}

		if res.SnapshotNeeded {
			data, encErr := snapshot.AppendEncode(s.writer.Buffer(), s.sim.View(), s.cat, snapshot.Extra{})
			require.NoError(t, encErr)

			s.writer.Submit(res.Tick, data)
		}

		if dt, ok := s.writer.DurableTick(); ok {
			s.link.Durable(dt)
		}

		return nil
	}

	east := &diskShard{dir: eastDir, addr: "world.east", history: 9001}
	west := &diskShard{dir: westDir, addr: "world.west", history: 9002, mail: mail{west: true, poison: 42}}

	boot(east)
	boot(west)

	defer func() {
		teardown(east, true)
		teardown(west, true)
	}()

	await(t, func() bool { return west.link.Stats().Sessions > 0 }, "west inbox stream")

	// Send one good message and one poisoned message from east to west.
	require.NoError(t, stepDisk(east, world.InputItem{
		Sender: world.PlayerIdentity("p"), Body: Send{To: string(west.addr), Count: 1, Nonce: 1},
	}))
	require.NoError(t, east.writer.Flush())
	require.NoError(t, stepDisk(east))

	await(t, func() bool { return west.link.Stats().Queued == 1 }, "first message queued on west")
	require.NoError(t, stepDisk(west))
	require.NoError(t, west.writer.Flush())
	require.NoError(t, stepDisk(west))

	// Now send the poison message (nonce 42).
	require.NoError(t, stepDisk(east, world.InputItem{
		Sender: world.PlayerIdentity("p"), Body: Send{To: string(west.addr), Count: 1, Nonce: 42},
	}))
	require.NoError(t, east.writer.Flush())
	require.NoError(t, stepDisk(east))

	await(t, func() bool { return west.link.Stats().Queued == 1 }, "poison message queued on west")

	err := stepDisk(west)
	require.ErrorIs(t, err, world.ErrTickPanicked)

	// Restart west from disk snapshots + halt.json.
	teardown(west, false)
	boot(west)

	await(t, func() bool {
		require.NoError(t, stepDisk(west))
		_ = west.writer.Flush()
		require.NoError(t, stepDisk(west))

		state, ok := streamState(t, js, inboxStream(west.addr))

		return ok && state.Msgs == 0
	}, "west to recover and dead-letter poisoned message")

	// halt.json was automatically cleared by snapshot.Writer after the post-recovery snapshot.
	_, halted, err := snapshot.ReadHalt(westDir)
	require.NoError(t, err)
	require.False(t, halted)

	ledger := readVar[Ledger](t, west.sim, "mail.Ledger")
	require.Equal(t, uint64(1), ledger.Got[string(east.addr)].Count)
	require.Equal(t, uint64(1), west.link.Stats().DeadLetters)
}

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
	require.ErrorIs(t, l.Recovered(n.shard, 0, 0, nil), intershard.ErrHistory)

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

	got := west.ledger().Got[string(g.addr)]
	require.Equal(t, uint64(1), got.Count, "valid message behind dropped dead letter must still be applied")
}
