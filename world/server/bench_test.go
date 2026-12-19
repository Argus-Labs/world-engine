package server_test

import (
	"context"
	"fmt"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/metric/noop"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"

	"github.com/argus-labs/world-engine/world"
	"github.com/argus-labs/world-engine/world/server"
)

const (
	tierSPlayers = 4
	tierSMobs    = 200
	tierSHits    = 10
)

type tierSLink struct {
	hits    [tierSHits]Pulse
	tick    int
	mu      sync.Mutex
	ran     int
	waiting int
	reached chan struct{}
}

var _ server.Link = (*tierSLink)(nil)

func (l *tierSLink) Recovered(*world.World, uint64, world.TickNum, []string) error { return nil }

func (l *tierSLink) Admit(dst []world.InputItem) ([]world.InputItem, []string) {
	for k := range l.hits {
		l.hits[k] = Pulse{Value: l.tick + k}
		dst = append(dst, world.InputItem{Sender: world.HostIdentity, Body: &l.hits[k]})
	}

	l.tick++

	return dst, nil
}

func (l *tierSLink) Committed(*world.TickResult, []world.Reply) []world.OutboxID {
	l.mu.Lock()
	defer l.mu.Unlock()

	l.ran++

	if l.reached != nil && l.ran >= l.waiting {
		close(l.reached)
		l.reached = nil
	}

	return nil
}

func (l *tierSLink) Durable(world.TickNum)       {}
func (l *tierSLink) Flush(context.Context) error { return nil }
func (l *tierSLink) Close(context.Context) error { return nil }

func (l *tierSLink) after(ticks int) <-chan struct{} {
	l.mu.Lock()
	defer l.mu.Unlock()

	reached := make(chan struct{})
	l.waiting, l.reached = l.ran+ticks, reached

	return reached
}

// -------------------------------------------------------------------------------------------------
// The benchmark
// -------------------------------------------------------------------------------------------------

type tierSMeasured struct {
	phases map[string]series
	whole  series
	frames series
	cpu    time.Duration
}

func measureTierS(tb testing.TB, reader *sdkmetric.ManualReader) tierSMeasured {
	tb.Helper()

	got := collect(tb, reader)

	var usage syscall.Rusage

	require.NoError(tb, syscall.Getrusage(syscall.RUSAGE_SELF, &usage))

	return tierSMeasured{
		phases: got.histogram(tb, server.MetricTickPhase, "world.tick.phase"),
		whole:  got.histogram(tb, server.MetricTickDuration, "")[""],
		frames: got.histogram(tb, server.MetricTickFrameSize, "")[""],
		cpu:    time.Duration(usage.Utime.Nano() + usage.Stime.Nano()),
	}
}

func tierSGame() (world.Factory, *tierSLink) {
	return game(tierSPlayers, withSignals, func(c *gameConfig) { c.mobs = tierSMobs }), &tierSLink{}
}

// BenchmarkTierSHost measures what the host costs around a Tier S tick with real clients and
// periodic snapshots.
func BenchmarkTierSHost(b *testing.B) {
	for _, rate := range []int{20, 2000} {
		b.Run(fmt.Sprintf("%dHz", rate), func(b *testing.B) { benchTierSHost(b, rate) })
	}
}

// BenchmarkTierSLoop measures the tick loop alone at Tier S without connected sessions.
func BenchmarkTierSLoop(b *testing.B) {
	for _, c := range []struct {
		name   string
		meters func() metric.MeterProvider
	}{
		{"NoExporter", func() metric.MeterProvider { return noop.NewMeterProvider() }},
		{"SDK", func() metric.MeterProvider {
			return sdkmetric.NewMeterProvider(sdkmetric.WithReader(sdkmetric.NewManualReader()))
		}},
	} {
		b.Run(c.name, func(b *testing.B) {
			factory, link := tierSGame()

			opts := options(b, b.TempDir(), factory)
			opts.MeterProvider = c.meters()
			opts.Links = []server.Link{link}

			h, err := server.New(opts, factory)
			require.NoError(b, err)

			b.Cleanup(func() { require.NoError(b, h.Close()) })

			tick := h.Ticker()

			for range 200 {
				tick()
			}

			b.ReportAllocs()

			for b.Loop() {
				tick()
			}
		})
	}
}

func benchTierSHost(b *testing.B, rate int) {
	b.Helper()

	warmUp := rate

	reader := sdkmetric.NewManualReader()
	meters := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))

	b.Cleanup(func() { _ = meters.Shutdown(context.Background()) })

	factory, link := tierSGame()

	opts := options(b, b.TempDir(), factory)
	opts.TickRate = rate
	opts.MeterProvider = meters
	opts.Links = []server.Link{link}
	opts.Sessions.CommandRate = 1_000_000
	opts.Sessions.CommandBurst = 1_000_000

	r := serve(b, opts, factory)
	catalog := r.host.Catalog()

	streams := make([]*stream, tierSPlayers)

	for i := range streams {
		p := newPlayer(b, i, r.url, catalog)
		p.eachMessage = func(l *stream) { p.hit(l) }

		b.Cleanup(p.closeIdle)

		l, err := p.open(nil)
		require.NoError(b, err)

		streams[i] = l
	}

	for i, l := range streams {
		require.Eventually(b, l.live, time.Minute, time.Millisecond, "player %d has no frames", i)
	}

	<-link.after(warmUp)

	before := measureTierS(b, reader)

	b.ReportAllocs()
	b.ResetTimer()

	<-link.after(b.N)

	b.StopTimer()

	after := measureTierS(b, reader)

	for i, l := range streams {
		require.True(b, l.open(), "player %d lost its session during the measurement", i)
	}

	require.NoError(b, r.stop())

	ticks := float64(after.whole.count - before.whole.count)
	perTick := func(now, then series) float64 { return (now.sum - then.sum) * 1e9 / ticks }

	for _, phase := range []string{"admit", "tick", "build", "write", "snapshot"} {
		b.ReportMetric(perTick(after.phases[phase], before.phases[phase]), phase+"-ns/op")
	}

	whole := perTick(after.whole, before.whole)

	b.ReportMetric(whole, "host-ns/op")
	b.ReportMetric(whole-perTick(after.phases["tick"], before.phases["tick"]), "around-ns/op")
	b.ReportMetric(perTick(after.phases["release"], before.phases["release"]), "release-ns/op")

	b.ReportMetric(float64(after.cpu-before.cpu)/ticks, "cpu-ns/op")
	b.ReportMetric((after.frames.sum-before.frames.sum)/ticks, "frame-B/op")
	b.ReportMetric(ticks, "ticks")
}
