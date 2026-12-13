package hosttest_test

import (
	"context"
	"fmt"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/attribute"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/argus-labs/world-engine/pkg/world"
	"github.com/argus-labs/world-engine/pkg/world/intershard"
	"github.com/argus-labs/world-engine/pkg/world/server"
)

// -------------------------------------------------------------------------------------------------
// The links of the measured shard
// -------------------------------------------------------------------------------------------------

// timed is an intershard.Link as the host calls it, with the time of every call added up and nothing
// else: none of the checks and reports the other tests wrap the link in. Reading the clock twice
// around a call costs about fifty nanoseconds, which is in the numbers.
type timed struct {
	inner *intershard.Link

	admit     atomic.Int64
	committed atomic.Int64
	durable   atomic.Int64
	// inputs counts the inputs the link's Admit appended.
	inputs atomic.Int64
}

var _ server.Link = (*timed)(nil)

func (l *timed) Recovered(shard *world.World, history uint64, durable world.TickNum) error {
	return l.inner.Recovered(shard, history, durable) //nolint:wrapcheck // the link's own error, for the host
}

func (l *timed) Admit(dst []world.Input) []world.Input {
	before, start := len(dst), time.Now()

	dst = l.inner.Admit(dst)

	l.admit.Add(int64(time.Since(start)))
	l.inputs.Add(int64(len(dst) - before))

	return dst
}

func (l *timed) Committed(res *world.TickResult, replies []world.Reply) {
	start := time.Now()

	l.inner.Committed(res, replies)

	l.committed.Add(int64(time.Since(start)))
}

func (l *timed) Durable(through world.TickNum) {
	start := time.Now()

	l.inner.Durable(through)

	l.durable.Add(int64(time.Since(start)))
}

func (l *timed) Close(ctx context.Context) error {
	return l.inner.Close(ctx) //nolint:wrapcheck // the link's own error, for the host
}

// steer is the link that tells the measured shard's game how much to post: one signal, in the
// first tick, and nothing after. It also counts the ticks.
type steer struct {
	want  Rate
	shard *world.World
	// set is true once the state holds the rate.
	set   bool
	ticks atomic.Int64
}

var _ server.Link = (*steer)(nil)

func (l *steer) Recovered(shard *world.World, _ uint64, _ world.TickNum) error {
	l.shard = shard

	return nil
}

func (l *steer) Admit(dst []world.Input) []world.Input {
	if l.set {
		return dst
	}

	return append(dst, world.Input{Sender: world.HostIdentity, Body: &l.want})
}

func (l *steer) Committed(*world.TickResult, []world.Reply) {
	if !l.set {
		ledger, _ := world.GetSingleton[Ledger](l.shard)
		l.set = ledger.Min == l.want.Min && ledger.Max == l.want.Max
	}

	l.ticks.Add(1)
}

func (l *steer) Durable(world.TickNum) {}

func (l *steer) Close(context.Context) error { return nil }

// -------------------------------------------------------------------------------------------------
// Reading what was measured
// -------------------------------------------------------------------------------------------------

// series is one histogram series: how many values it has, and their sum.
type series struct {
	count uint64
	sum   float64
}

// costSample is what the measured shard's host, its link and its process say at one moment.
type costSample struct {
	// phases are the host's tick phases, in seconds, and whole the whole tick.
	phases map[string]series
	whole  series
	// admit, committed and durable are the time spent in the link's calls, and inputs the inputs it
	// admitted.
	admit, committed, durable, inputs int64
	stats                             intershard.Stats
	ticks                             int64
	cpu                               time.Duration
}

// measuredShard is the shard whose host is measured, in the benchmark's own process.
type measuredShard struct {
	host   *server.Server
	reader *sdkmetric.ManualReader
	link   *intershard.Link
	timed  *timed
	steer  *steer
	cancel context.CancelFunc
	done   chan error
}

func (m *measuredShard) sample(tb testing.TB) costSample {
	tb.Helper()

	var data metricdata.ResourceMetrics

	require.NoError(tb, m.reader.Collect(context.Background(), &data))

	out := costSample{phases: make(map[string]series), ticks: m.steer.ticks.Load()}

	for _, scope := range data.ScopeMetrics {
		for _, metric := range scope.Metrics {
			histogram, ok := metric.Data.(metricdata.Histogram[float64])
			if !ok {
				continue
			}

			for _, point := range histogram.DataPoints {
				one := series{count: point.Count, sum: point.Sum}

				switch metric.Name {
				case server.MetricTickDuration:
					out.whole = one
				case server.MetricTickPhase:
					phase, _ := point.Attributes.Value(attribute.Key("world.tick.phase"))
					out.phases[phase.AsString()] = one
				}
			}
		}
	}

	if m.timed != nil {
		out.admit, out.committed, out.durable = m.timed.admit.Load(), m.timed.committed.Load(), m.timed.durable.Load()
		out.inputs = m.timed.inputs.Load()
		out.stats = m.link.Stats()
	}

	var usage syscall.Rusage

	require.NoError(tb, syscall.Getrusage(syscall.RUSAGE_SELF, &usage))

	out.cpu = time.Duration(usage.Utime.Nano() + usage.Stime.Nano())

	return out
}

// serveMeasured starts the east shard's host in this process, with the bare link or with none,
// posting out messages a tick.
func serveMeasured(b *testing.B, w *testWorld, linked bool, out uint32) *measuredShard {
	b.Helper()

	s := w.east
	mods := s.game.modules()

	lock, catalog, err := wireOf(mods)
	require.NoError(b, err)

	reader := sdkmetric.NewManualReader()
	meters := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))

	b.Cleanup(func() { _ = meters.Shutdown(context.Background()) })

	opts := w.hostOptions(s, lock)
	opts.MeterProvider = meters
	opts.Log = zerolog.Nop()

	m := &measuredShard{reader: reader, steer: &steer{want: Rate{Min: out, Max: out}}, done: make(chan error, 1)}

	if linked {
		conn, err := connect(w.broker.url(), string(s.game.address()))
		require.NoError(b, err)
		b.Cleanup(conn.Close)

		m.link, err = intershard.New(intershard.Options{
			Address: s.game.address(), Conn: conn, Catalog: catalog, TickRate: opts.TickRate,
			Meter: linkMeter(&opts),
		})
		require.NoError(b, err)

		m.timed = &timed{inner: m.link}
		opts.Links = []server.Link{m.timed, m.steer}
	} else {
		opts.Links = []server.Link{m.steer}
	}

	m.host, err = server.New(opts, mods...)
	require.NoError(b, err)

	ctx, cancel := context.WithCancel(context.Background())
	m.cancel = cancel

	go func() { m.done <- m.host.Serve(ctx) }()

	b.Cleanup(func() { _ = m.stop() })

	return m
}

// stop ends the host cleanly. It may be called more than once.
func (m *measuredShard) stop() error {
	m.cancel()

	select {
	case err := <-m.done:
		m.done <- err

		return err
	case <-time.After(waitLimit()):
		return context.DeadlineExceeded
	}
}

// -------------------------------------------------------------------------------------------------
// The benchmark
// -------------------------------------------------------------------------------------------------

// linkCost is one case of the benchmark.
type linkCost struct {
	name string
	// linked gives the measured shard its link, out is how many messages a tick it posts, and in
	// how many a tick the other shard posts to it.
	linked  bool
	out, in uint32
}

// BenchmarkLinkCost measures what the inter-shard link adds to a host's tick. The measured shard
// runs in a real host in this process, on a loopback port with a file journal that syncs every
// batch, with the bare intershard.Link in its Options.Links; the other shard and the broker are
// processes of their own, so that nothing of theirs is in the numbers. One iteration is one
// tick. The cases:
//
//   - no-link: the same game, intershard.Module included, in a host with no link. The baseline.
//   - idle: the link, and no message either way. What a shard pays for having a link.
//   - send-10: the shard posts 10 messages a tick and takes none.
//   - recv-10: the shard takes 10 messages a tick and posts none.
//   - both-10: it posts 10 a tick and takes 10 a tick.
//
// The numbers, in nanoseconds a tick unless they say otherwise:
//
//   - link-admit-ns, link-committed-ns, link-durable-ns: the time inside the link's three calls,
//     on the tick loop's goroutine, and link-ns their sum. This is the link's own cost.
//   - admit-ns, tick-ns, journal-ns, build-ns, write-ns, host-ns: the host's phases and the whole
//     tick, from the host's own metrics. The link's calls are inside admit and write. The inputs
//     the link admits also cost the tick and the journal: compare with no-link.
//   - inputs/tick: the inputs the link admitted; posted/tick, applied/tick: the messages the shard
//     posted and applied, as measured; outbox and peer-outbox: the messages the two shards'
//     outboxes held at the end, which say whether the publishers kept up.
//   - cpu-ns: the processor time of the whole process a tick. allocs/op and B/op are of the whole
//     process too: the tick loop, the journal's writer and the link's publisher, reader and
//     acknowledger with the NATS client under them. The difference to no-link is what the link adds.
//
// At 20Hz every tick starts cold, as in a deployed shard; at 100Hz less so, and at 400Hz hardly at
// all, so the same work costs less the faster the shard ticks. A link publishes one message at a
// time to a destination, so ten messages a tick is a thousand broker round trips a second at 100Hz
// and four thousand at 400Hz. A broker on the same machine kept up with both where this was
// written, as long as the machine had little else to do: outbox and peer-outbox stay at a few
// ticks' messages. With the machine busy the 400Hz cases fell behind (about 2,700 messages a
// second got through), the outboxes grew for as long as the case ran and applied/tick stayed below
// ten. Such a run measures a link that is behind: read outbox and applied/tick before the times.
// Wall-clock numbers on a shared machine are indicative.
//
//	taskset -c 0-5 go test ./pkg/world/intershard/hosttest -run '^$' -bench 'LinkCost/100Hz' -benchtime 1000x
//	taskset -c 0-5 go test ./pkg/world/intershard/hosttest -run '^$' -bench 'LinkCost/20Hz' -benchtime 300x
//	taskset -c 0-5 go test ./pkg/world/intershard/hosttest -run '^$' -bench 'LinkCost/400Hz' -benchtime 2000x
func BenchmarkLinkCost(b *testing.B) {
	cases := []linkCost{
		{name: "no-link"},
		{name: "idle", linked: true},
		{name: "send-10", linked: true, out: 10},
		{name: "recv-10", linked: true, in: 10},
		{name: "both-10", linked: true, out: 10, in: 10},
	}

	for _, rate := range []int{100, 20, 400} {
		for _, c := range cases {
			b.Run(fmt.Sprintf("%dHz/%s", rate, c.name), func(b *testing.B) { benchLinkCost(b, rate, c) })
		}
	}
}

func benchLinkCost(b *testing.B, rate int, c linkCost) {
	b.Helper()

	w := newWorld(b, worldOptions{rate: rate})

	// The other shard, in a process of its own, posting what the case says.
	w.launch(w.west, "")
	w.await("west to serve", w.west.serving)

	m := serveMeasured(b, w, c.linked, c.out)

	w.setRate(w.west, c.in, c.in)

	// A second of ticks, and then the traffic of the case in both directions: the streams exist,
	// the pools are full.
	warm := int64(rate)

	w.await("the measured shard to warm up", func() bool {
		if m.steer.ticks.Load() < warm {
			return false
		}

		if !c.linked {
			return true
		}

		stats := m.link.Stats()
		sending := c.out == 0 || stats.AcksCommitted >= uint64(10*c.out)
		receiving := c.in == 0 || stats.Applied >= uint64(10*c.in)

		return sending && receiving
	})

	before := m.sample(b)

	b.ReportAllocs()
	b.ResetTimer()

	until := before.ticks + int64(b.N)

	for m.steer.ticks.Load() < until {
		// Polling: the host ticks by its own clock.
		time.Sleep(time.Second / time.Duration(4*rate))
	}

	b.StopTimer()

	after := m.sample(b)
	peer := w.west.status()

	w.check()
	require.NoError(b, m.stop())

	ticks := float64(after.whole.count - before.whole.count)
	perTick := func(now, then series) float64 { return (now.sum - then.sum) * 1e9 / ticks }

	if c.linked {
		admit := float64(after.admit-before.admit) / ticks
		committed := float64(after.committed-before.committed) / ticks
		durable := float64(after.durable-before.durable) / ticks

		b.ReportMetric(admit, "link-admit-ns/op")
		b.ReportMetric(committed, "link-committed-ns/op")
		b.ReportMetric(durable, "link-durable-ns/op")
		b.ReportMetric(admit+committed+durable, "link-ns/op")
		b.ReportMetric(float64(after.inputs-before.inputs)/ticks, "inputs/tick")
		b.ReportMetric(float64(after.stats.Posted-before.stats.Posted)/ticks, "posted/tick")
		b.ReportMetric(float64(after.stats.Applied-before.stats.Applied)/ticks, "applied/tick")
		b.ReportMetric(float64(after.stats.OutboxDepth), "outbox")
		b.ReportMetric(float64(peer.Link.OutboxDepth), "peer-outbox")
	}

	for _, phase := range []string{"admit", "tick", "journal", "build", "write"} {
		b.ReportMetric(perTick(after.phases[phase], before.phases[phase]), phase+"-ns/op")
	}

	b.ReportMetric(perTick(after.whole, before.whole), "host-ns/op")
	b.ReportMetric(float64(after.cpu-before.cpu)/ticks, "cpu-ns/op")
	b.ReportMetric(ticks, "ticks")
}
