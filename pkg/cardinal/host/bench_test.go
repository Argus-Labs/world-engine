package host_test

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

	"github.com/argus-labs/world-engine/internal/testgame/combat"
	"github.com/argus-labs/world-engine/pkg/cardinal"
	"github.com/argus-labs/world-engine/pkg/cardinal/host"
	"github.com/argus-labs/world-engine/pkg/cardinal/transport"
)

// -------------------------------------------------------------------------------------------------
// Synthetic workload of replicated positions and player commands.
const (
	tierSPlayers = 4
	tierSMobs    = 200
	tierSHits    = 10
)

type SeedTierS struct {
	Entities  cardinal.Entities
	Positions cardinal.Write[combat.Position]
}

func (s SeedTierS) Run(cardinal.Tick) {
	for i := range tierSMobs {
		s.Positions.Set(s.Entities.Spawn(cardinal.HostIdentity), combat.Position{X: float64(i)})
	}
}

type tierSLink struct {
	hits    [tierSHits]combat.Pulse
	tick    int
	mu      sync.Mutex
	ran     int
	waiting int
	reached chan struct{}
}

var _ host.Link = (*tierSLink)(nil)

func (l *tierSLink) Recovered(*cardinal.Shard, uint64, cardinal.TickNum) error { return nil }

func (l *tierSLink) Admit(dst []cardinal.Input) []cardinal.Input {
	for k := range l.hits {
		l.hits[k] = combat.Pulse{Value: l.tick + k}
		dst = append(dst, cardinal.Input{Sender: cardinal.HostIdentity, Body: &l.hits[k]})
	}

	l.tick++

	return dst
}

func (l *tierSLink) Committed(*cardinal.TickResult, []cardinal.Reply) {
	l.mu.Lock()
	defer l.mu.Unlock()

	l.ran++

	if l.reached != nil && l.ran >= l.waiting {
		close(l.reached)
		l.reached = nil
	}
}

func (l *tierSLink) Durable(cardinal.TickNum)    {}
func (l *tierSLink) Close(context.Context) error { return nil }

// after returns a channel that is closed when the shard has run ticks more ticks.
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

// tierSMeasured is what the host's metrics, and the process, say at one moment.
type tierSMeasured struct {
	phases map[string]series
	whole  series
	frames series
	held   series
	cpu    time.Duration
}

func measureTierS(tb testing.TB, reader *sdkmetric.ManualReader) tierSMeasured {
	tb.Helper()

	got := collect(tb, reader)

	var usage syscall.Rusage

	require.NoError(tb, syscall.Getrusage(syscall.RUSAGE_SELF, &usage))

	// Combat declares no command durable: no reply is held, and nothing is recorded of it.
	var held series
	if _, ok := got[host.MetricRepliesHeld]; ok {
		held = got.histogram(tb, host.MetricRepliesHeld, "")[""]
	}

	return tierSMeasured{
		phases: got.histogram(tb, host.MetricTickPhase, "cardinal.tick.phase"),
		whole:  got.histogram(tb, host.MetricTickDuration, "")[""],
		frames: got.histogram(tb, host.MetricTickFrameSize, "")[""],
		held:   held,
		cpu:    time.Duration(usage.Utime.Nano() + usage.Stime.Nano()),
	}
}

// BenchmarkTierSHost measures what the host costs around a Tier S combat tick: a real host on a
// loopback port with a file journal that syncs every batch, four clients that each mirror the
// shard over the real transport and send one command a tick, and ten input signals a tick from a
// link. One iteration is one tick. The numbers are the host's own phase metrics over the measured
// ticks, in nanoseconds a tick:
//
//   - admit-ns: taking what the sessions received and asking the link;
//   - tick-ns: the shard's systems and commit, which is what combat's own benchmark measures;
//   - journal-ns: encoding the tick's record and handing it to the journal's writer, and on a
//     snapshot tick encoding the snapshot;
//   - build-ns: building the four sessions' frames;
//   - write-ns: copying each frame to its session's queue and handing out the replies;
//   - host-ns: the whole boundary, which is the sum of the five;
//   - around-ns: host-ns less tick-ns, the cost of being a server;
//   - release-ns: the loop's work when the journal has made ticks durable, a tick: queueing the
//     held replies to durable commands for their sessions and telling the link. It is not in
//     host-ns: it runs when the journal's writer says so, after the tick or between two ticks;
//   - held-ns: how long the replies to durable commands waited for the journal, on average: a
//     tick's commit record goes to storage with the next tick's record, so up to about a tick
//     interval and a sync, and no work of the loop's. Combat declares no command durable, so this
//     world reports none.
//
// These are the tick loop's goroutine alone. The sessions' writers put the frames on their sockets
// and the journal's writer syncs the log on goroutines of their own: cpu-ns is the processor time
// of the whole process a tick, which has those in it, and the four clients too, since they run in
// the benchmark's process. frame-B is the size of a tick's four frames together.
//
// The 20Hz case is a paced shard: between two ticks the processor has gone on to
// other things, and every tick starts cold. The 2000Hz case leaves it no time to.
//
//	taskset -c 0-5 go test ./pkg/cardinal/host -run '^$' -bench TierSHost -benchtime 600x
func BenchmarkTierSHost(b *testing.B) {
	for _, rate := range []int{20, 2000} {
		b.Run(fmt.Sprintf("%dHz", rate), func(b *testing.B) { benchTierSHost(b, rate) })
	}
}

func tierSGame() ([]cardinal.ModuleDef, *tierSLink) {
	return game(tierSPlayers, cardinal.Module("load", cardinal.Init[SeedTierS]()), transport.Module()), &tierSLink{}
}

// BenchmarkTierSLoop is the tick loop alone at Tier S: a host with its file journal and its
// telemetry and no session, ticked back to back on the benchmark's goroutine. One iteration is one
// tick boundary: taking the link's ten input signals, the tick through the journal's driver, a
// frame build for nobody. Set beside combat's own benchmark of the tick, the difference is what
// the loop adds when the processor is warm, and allocs/op what it allocates, with the journal's
// writer, which runs beside it, counted in.
//
//   - NoExporter is a host whose process exports no metrics.
//   - SDK is a host whose metrics are collected.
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
			mods, link := tierSGame()

			opts := options(b, b.TempDir(), mods)
			opts.MeterProvider = c.meters()
			opts.Links = []host.Link{link}

			h, err := host.New(opts, mods...)
			require.NoError(b, err)

			b.Cleanup(func() { _ = h.Close() })

			tick := h.Ticker()

			for range 200 {
				tick()
			}

			b.ReportAllocs()
			b.ResetTimer()

			for range b.N {
				tick()
			}
		})
	}
}

func benchTierSHost(b *testing.B, rate int) {
	b.Helper()

	// The measured ticks follow a second of warm-up: the sessions' baselines, and the pools filling.
	warmUp := rate

	reader := sdkmetric.NewManualReader()
	meters := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))

	b.Cleanup(func() { _ = meters.Shutdown(context.Background()) })

	mods, link := tierSGame()

	opts := options(b, b.TempDir(), mods)
	opts.TickRate = rate
	opts.MeterProvider = meters
	opts.Links = []host.Link{link}
	opts.Sessions.CommandRate = 1_000_000
	opts.Sessions.CommandBurst = 1_000_000

	r := serve(b, opts, mods)
	catalog := r.host.Catalog()

	streams := make([]*stream, tierSPlayers)

	for i := range streams {
		p := newPlayer(b, i, r.url, catalog)
		// One command for every message the session receives: one a tick.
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

	for _, phase := range []string{"admit", "tick", "journal", "build", "write"} {
		b.ReportMetric(perTick(after.phases[phase], before.phases[phase]), phase+"-ns/op")
	}

	whole := perTick(after.whole, before.whole)

	b.ReportMetric(whole, "host-ns/op")
	b.ReportMetric(whole-perTick(after.phases["tick"], before.phases["tick"]), "around-ns/op")
	b.ReportMetric(perTick(after.phases["release"], before.phases["release"]), "release-ns/op")

	if released := after.held.count - before.held.count; released > 0 {
		b.ReportMetric((after.held.sum-before.held.sum)*1e9/float64(released), "held-ns/op")
	}

	b.ReportMetric(float64(after.cpu-before.cpu)/ticks, "cpu-ns/op")
	b.ReportMetric((after.frames.sum-before.frames.sum)/ticks, "frame-B/op")
	b.ReportMetric(ticks, "ticks")
}
