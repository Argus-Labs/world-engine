package fullstack_test

import (
	"cmp"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"runtime"
	"slices"
	"strconv"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/metric/noop"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/argus-labs/world-engine/pkg/cardinal"
	"github.com/argus-labs/world-engine/pkg/cardinal/host"
	"github.com/argus-labs/world-engine/pkg/cardinal/transport"
	"github.com/argus-labs/world-engine/pkg/examples/rampage/arena"
	"github.com/argus-labs/world-engine/pkg/examples/rampage/shard/game"
)

// -------------------------------------------------------------------------------------------------
// The clients, in a process of their own
// -------------------------------------------------------------------------------------------------

const (
	// clientsURLEnv, when set, makes the test binary a process of clients: it plays the shard at
	// that address and runs none of its tests.
	clientsURLEnv = "RAMPAGE_FULLSTACK_CLIENTS_URL"
	// clientsEnv is how many clients that process plays.
	clientsEnv = "RAMPAGE_FULLSTACK_CLIENTS"
)

// childTB is what the players of a client process report to: a failure is printed and ends the
// process.
type childTB struct {
	testing.TB
}

func (childTB) Helper() {}

func (childTB) Logf(format string, args ...any) { fmt.Fprintf(os.Stderr, format+"\n", args...) }

func (childTB) Errorf(format string, args ...any) { fmt.Fprintf(os.Stderr, format+"\n", args...) }

func (childTB) FailNow() { os.Exit(1) }

func (childTB) Cleanup(func()) {}

// clientsMain is the main function of a process of clients. It does not return.
func clientsMain(url string) {
	tb := childTB{}

	count, err := strconv.Atoi(os.Getenv(clientsEnv))
	require.NoError(tb, err, clientsEnv)

	// The catalog is the game's, whatever the size of its arena.
	mods, err := game.Modules(arena.TierS())
	require.NoError(tb, err)

	_, catalog, err := game.Bind(cardinal.ShardOptions{}, mods)
	require.NoError(tb, err)

	// The parent holds the other end of stdin for as long as it wants clients.
	go func() {
		_, _ = io.Copy(io.Discard, os.Stdin)

		os.Exit(0)
	}()

	f := &field{catalog: catalog, orders: newOrders(tb, catalog), players: count, rough: true, calm: true}
	f.url.Store(&url)

	for i := range count {
		go newPlayer(tb, f, i).play(steady)
	}

	select {}
}

// startClients starts a process of count clients that play the shard at url until the benchmark
// ends.
func startClients(tb testing.TB, url string, count int) {
	tb.Helper()

	exe, err := os.Executable()
	require.NoError(tb, err)

	ctx, cancel := context.WithCancel(context.Background())

	cmd := exec.CommandContext(ctx, exe)

	cmd.Env = append(os.Environ(), clientsURLEnv+"="+url, clientsEnv+"="+strconv.Itoa(count))
	cmd.Stderr = os.Stderr

	stdin, err := cmd.StdinPipe()
	require.NoError(tb, err)

	exited, err := spawn(cmd)
	require.NoError(tb, err)

	tb.Cleanup(func() {
		_ = stdin.Close()

		cancel()
		<-exited
	})
}

// -------------------------------------------------------------------------------------------------
// What is measured
// -------------------------------------------------------------------------------------------------

// tap is a meter provider that passes everything on to another and keeps, tick by tick, the values
// the host records of its tick loop: the histograms of a collector say how long the phases took
// together, and not what a typical tick is like.
type tap struct {
	metric.MeterProvider

	mu sync.Mutex
	on bool
	// samples holds the recorded values by series: a phase's name, "boundary" for the whole tick
	// boundary, "held" for how long each batch of replies to durable commands waited for the
	// journal, "frames" for the size of a tick's frames.
	samples map[string][]float64
}

func (t *tap) Meter(name string, opts ...metric.MeterOption) metric.Meter {
	return tapMeter{Meter: t.MeterProvider.Meter(name, opts...), tap: t}
}

func (t *tap) add(series string, value float64) {
	t.mu.Lock()
	defer t.mu.Unlock()

	if t.on {
		t.samples[series] = append(t.samples[series], value)
	}
}

// measure starts or stops keeping values.
func (t *tap) measure(on bool) {
	t.mu.Lock()
	defer t.mu.Unlock()

	t.on = on
}

type tapMeter struct {
	metric.Meter

	tap *tap
}

func (m tapMeter) Float64Histogram(
	name string, opts ...metric.Float64HistogramOption,
) (metric.Float64Histogram, error) {
	h, err := m.Meter.Float64Histogram(name, opts...)
	if err != nil {
		return nil, err //nolint:wrapcheck // the provider's own error
	}

	switch name {
	case host.MetricTickPhase:
		return tapSeconds{Float64Histogram: h, tap: m.tap}, nil
	case host.MetricTickDuration:
		return tapSeconds{Float64Histogram: h, tap: m.tap, series: "boundary"}, nil
	case host.MetricRepliesHeld:
		return tapSeconds{Float64Histogram: h, tap: m.tap, series: "held"}, nil
	}

	return h, nil
}

func (m tapMeter) Int64Histogram(name string, opts ...metric.Int64HistogramOption) (metric.Int64Histogram, error) {
	h, err := m.Meter.Int64Histogram(name, opts...)
	if err != nil {
		return nil, err //nolint:wrapcheck // the provider's own error
	}

	if name == host.MetricTickFrameSize {
		return tapBytes{Int64Histogram: h, tap: m.tap}, nil
	}

	return h, nil
}

type tapSeconds struct {
	metric.Float64Histogram

	tap *tap
	// series is the name the values are kept under. With none they are a phase's, kept under the
	// phase's name.
	series string
}

// Record passes the value on and keeps it. The host records a tick's phases after it has taken
// the tick's last timestamp, so what this costs is in no phase.
func (h tapSeconds) Record(ctx context.Context, seconds float64, opts ...metric.RecordOption) {
	h.Float64Histogram.Record(ctx, seconds, opts...)

	series := h.series

	if series == "" {
		set := metric.NewRecordConfig(opts).Attributes()
		name, _ := set.Value(attribute.Key("cardinal.tick.phase"))
		series = name.AsString()
	}

	h.tap.add(series, seconds*1e9)
}

type tapBytes struct {
	metric.Int64Histogram

	tap *tap
}

func (h tapBytes) Record(ctx context.Context, size int64, opts ...metric.RecordOption) {
	h.Int64Histogram.Record(ctx, size, opts...)
	h.tap.add("frames", float64(size))
}

// probe is a link that counts the ticks and looks at the arena, so that the benchmark can wait
// for a tick and can say what load the measured ticks carried.
type probe struct {
	mu      sync.Mutex
	shard   *cardinal.Shard
	ran     int
	waiting int
	reached chan struct{}
	// commands counts the commands the ticks ran.
	commands int
}

var _ host.Link = (*probe)(nil)

func (p *probe) Recovered(shard *cardinal.Shard, _ uint64, _ cardinal.TickNum) error {
	p.mu.Lock()
	defer p.mu.Unlock()

	p.shard = shard

	return nil
}

func (p *probe) Admit(dst []cardinal.Input) []cardinal.Input { return dst }

func (p *probe) Committed(res *cardinal.TickResult, _ []cardinal.Reply) {
	p.mu.Lock()
	defer p.mu.Unlock()

	p.ran++

	for i := range res.Replies {
		if res.Replies[i].Seq != 0 {
			p.commands++
		}
	}

	if p.reached != nil && p.ran >= p.waiting {
		close(p.reached)
		p.reached = nil
	}
}

func (p *probe) Durable(cardinal.TickNum) {}

func (p *probe) Close(context.Context) error { return nil }

// after returns a channel that is closed when the shard has run ticks more ticks.
func (p *probe) after(ticks int) <-chan struct{} {
	p.mu.Lock()
	defer p.mu.Unlock()

	reached := make(chan struct{})
	p.waiting, p.reached = p.ran+ticks, reached

	return reached
}

// arenaNow is what the arena looks like at one moment.
type arenaNow struct {
	heroes, mobs int
	slain        uint64
	commands     int
}

// look reads the arena between two ticks. It takes the probe's lock, which the tick loop holds
// while it is in Committed and at no other time, and the shard is read for a few hundred
// nanoseconds: a tick that begins meanwhile is not waited for, and so the benchmark looks only
// before and after the ticks it measures.
func (p *probe) look(tb testing.TB) arenaNow {
	tb.Helper()

	p.mu.Lock()
	defer p.mu.Unlock()

	view := p.shard.View()
	out := arenaNow{commands: p.commands}

	if table, ok := view.TableByName("arena.Hero"); ok {
		out.heroes = table.Len()
	}

	if table, ok := view.TableByName("arena.Mob"); ok {
		out.mobs = table.Len()
	}

	for i := range view.Singletons() {
		if entry, value := view.Singleton(i); entry.Name == "arena.Wave" {
			out.slain = (*arena.Wave)(value).Slain
		}
	}

	return out
}

// quantile returns the q-quantile of sorted values.
func quantile(sorted []float64, q float64) float64 {
	if len(sorted) == 0 {
		return 0
	}

	return sorted[min(int(q*float64(len(sorted))), len(sorted)-1)]
}

func mean(values []float64) float64 {
	sum := 0.0
	for _, v := range values {
		sum += v
	}

	return sum / float64(max(len(values), 1))
}

// -------------------------------------------------------------------------------------------------
// The benchmark
// -------------------------------------------------------------------------------------------------

// BenchmarkTierS measures the whole tick boundary of the example's shard at Tier S: the game as
// the shard binary runs it (the arena with four heroes and about two hundred mobs, combat, the
// session signals), behind a real host on a loopback port, with a file journal that syncs every
// batch, and four clients that each mirror the shard over the real transport and fight, about one
// command a tick each. The clients are in a process of their own, so that what this process
// allocates and burns is the shard's.
//
// One iteration is one tick. The numbers are the host's own phase metrics, kept tick by tick:
//
//   - admit: taking what the sessions received;
//   - tick: the shard's systems and commit;
//   - journal: encoding the tick's record and handing it to the journal's writer, and on a
//     snapshot tick encoding the snapshot;
//   - build: building the four sessions' frames;
//   - write: copying each frame to its session's queue and handing out the replies;
//   - boundary: all five, from the moment the loop wakes for a tick to the moment it has nothing
//     left to do for it.
//
// For each the median of the measured ticks is reported as <phase>-p50-ns and the mean as
// <phase>-ns/op, and for the boundary the 99th percentile too. These are the tick loop's
// goroutine alone: the sessions' writers put the frames on their sockets and the journal's writer
// syncs the log on goroutines of their own. cpu-ns/op is the processor time of the whole process
// a tick, which has those in it, and allocs/op and B/op are the whole process's as well.
// frame-B/op is the size of a tick's four frames together; mobs, cmds/op and slain/op say what the
// measured ticks carried.
//
// At 20Hz the shard runs at Rampage's tick rate: between two ticks the processor has gone on to
// other things, and every tick starts cold. At 2000Hz it has no time to. The difference between
// the two is what pacing costs.
//
// The journal is in the test's temporary directory, or in RAMPAGE_FULLSTACK_JOURNAL when that is
// set: a sync is free on a file system that is memory. See tier_s.sh beside this file.
//
// Two more variables are for looking into a number. RAMPAGE_FULLSTACK_SYSTEMS=1 logs the mean
// time a measured tick spent in each system and in the commit, from the host's own histograms.
// RAMPAGE_FULLSTACK_METERS=noop gives the host a meter provider that drops what it is given, as
// a process that exports no metrics has: the difference is what the collector costs.
func BenchmarkTierS(b *testing.B) {
	for _, rate := range []int{20, 2000} {
		b.Run(fmt.Sprintf("%dHz", rate), func(b *testing.B) { benchTierS(b, rate) })
	}
}

func benchTierS(b *testing.B, rate int) {
	b.Helper()

	// The mobs walk in from the rim, which takes them a few hundred ticks: only then is a tick a
	// tick of the fight.
	const warmUp = 400

	cfg := arena.TierS()

	mods, err := game.Modules(cfg)
	require.NoError(b, err)

	dir := b.TempDir()
	if named := os.Getenv("RAMPAGE_FULLSTACK_JOURNAL"); named != "" {
		//nolint:usetesting // a directory on the file system the caller named, which b.TempDir is not
		dir, err = os.MkdirTemp(named, "tier-s-")
		require.NoError(b, err)

		b.Cleanup(func() { _ = os.RemoveAll(dir) })
	}

	reader := sdkmetric.NewManualReader()
	sdk := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))

	b.Cleanup(func() { _ = sdk.Shutdown(context.Background()) })

	meters := &tap{MeterProvider: sdk, samples: map[string][]float64{}}

	// A process that exports no metrics has a provider that drops what it is given. The host
	// still measures its phases, and the tap still keeps them.
	if os.Getenv("RAMPAGE_FULLSTACK_METERS") == "noop" {
		meters.MeterProvider = noop.NewMeterProvider()
	}

	link := &probe{}

	opts := host.Options{
		Project: "rampage", ShardID: "tier-s", TickRate: rate, Listen: "127.0.0.1:0",
		JournalDir: dir, ModuleConfig: cfg.Encode(),
		Lock: game.WireLock(), Codecs: game.WireCodecs(),
		Authenticator: transport.DevAuthenticator{},
		MeterProvider: meters, Links: []host.Link{link},
		Log: zerolog.New(zerolog.NewTestWriter(b)).Level(zerolog.WarnLevel),
	}
	opts.Sessions.CommandRate, opts.Sessions.CommandBurst = 1_000_000, 1_000_000

	h, err := host.New(opts, mods...)
	require.NoError(b, err)

	ctx, cancel := context.WithCancel(context.Background())
	served := make(chan error, 1)

	go func() { served <- h.Serve(ctx) }()

	stop := sync.OnceValue(func() error {
		cancel()

		return <-served
	})

	b.Cleanup(func() { _ = stop() })

	startClients(b, "http://"+h.Addr().String(), cfg.Seats)

	select {
	case <-link.after(warmUp):
	case <-time.After(5 * time.Minute):
		require.FailNow(b, "the shard did not run its warm-up ticks")
	}

	var (
		usage, usageAfter syscall.Rusage
		mem, memAfter     runtime.MemStats
	)

	before := link.look(b)
	require.Equal(b, cfg.Seats, before.heroes, "every client has a hero")

	systemsBefore := systemTimes(b, reader)

	require.NoError(b, syscall.Getrusage(syscall.RUSAGE_SELF, &usage))
	runtime.ReadMemStats(&mem)
	meters.measure(true)

	b.ReportAllocs()
	b.ResetTimer()

	<-link.after(b.N)

	b.StopTimer()
	meters.measure(false)
	runtime.ReadMemStats(&memAfter)
	require.NoError(b, syscall.Getrusage(syscall.RUSAGE_SELF, &usageAfter))

	after := link.look(b)
	systemsAfter := systemTimes(b, reader)

	require.NoError(b, stop())

	// The testing package runs a benchmark once with one iteration before the run that counts,
	// and keeps only the first lines a benchmark logs: the table is of the run that counts.
	if os.Getenv("RAMPAGE_FULLSTACK_SYSTEMS") != "" && b.N > 1 {
		logSystems(b, systemsBefore, systemsAfter)
	}

	meters.mu.Lock()
	defer meters.mu.Unlock()

	ticks := float64(len(meters.samples["boundary"]))
	require.Positive(b, ticks)

	for _, series := range []string{"admit", "tick", "journal", "build", "write", "boundary"} {
		values := slices.Sorted(slices.Values(meters.samples[series]))

		b.ReportMetric(mean(values), series+"-ns/op")
		b.ReportMetric(quantile(values, 0.5), series+"-p50-ns")

		if series == "boundary" {
			b.ReportMetric(quantile(values, 0.99), series+"-p99-ns")
		}
	}

	// What is no part of a boundary: the loop's work when the journal has made ticks durable,
	// each time it has, and how long each batch of replies to durable commands (the heroes'
	// casts) waited for that, which is up to about a tick interval and a sync: a tick's commit
	// record goes to storage with the next tick's record. The first is a mean over the ticks,
	// since one release can be for several.
	release := meters.samples["release"]

	total := 0.0
	for _, v := range release {
		total += v
	}

	b.ReportMetric(total/ticks, "release-ns/op")
	b.ReportMetric(quantile(slices.Sorted(slices.Values(release)), 0.5), "release-p50-ns")

	if held := slices.Sorted(slices.Values(meters.samples["held"])); len(held) > 0 {
		b.ReportMetric(quantile(held, 0.5), "held-p50-ns")
		b.ReportMetric(quantile(held, 0.99), "held-p99-ns")
		b.ReportMetric(held[len(held)-1], "held-max-ns")
	}

	cpu := func(u *syscall.Rusage) float64 { return float64(u.Utime.Nano() + u.Stime.Nano()) }

	b.ReportMetric((cpu(&usageAfter)-cpu(&usage))/ticks, "cpu-ns/op")
	b.ReportMetric(mean(meters.samples["frames"]), "frame-B/op")
	b.ReportMetric(float64(memAfter.NumGC-mem.NumGC), "gcs")
	b.ReportMetric(float64(before.mobs+after.mobs)/2, "mobs")
	b.ReportMetric(float64(after.commands-before.commands)/ticks, "cmds/op")
	b.ReportMetric(float64(after.slain-before.slain)/ticks, "slain/op")

	// It was the fight the budget is about, at both ends of the measurement.
	require.Equal(b, cfg.Seats, after.heroes)
	require.Greater(b, min(before.mobs, after.mobs), cfg.Mobs*3/4, "the arena was not full")

	// A client acts once for every frame it applies: at a rate no client keeps up with, it sends
	// less than one command a tick.
	if rate <= 100 {
		require.Greater(b, after.commands-before.commands, b.N, "the clients sent less than a command a tick")
	}
}

// spent is the time a histogram of the host has recorded for one system, or for the commit.
type spent struct {
	count uint64
	sum   float64
}

// systemTimes reads, from the collector, how long each system and the commit have taken so far.
func systemTimes(tb testing.TB, reader *sdkmetric.ManualReader) map[string]spent {
	tb.Helper()

	var data metricdata.ResourceMetrics

	require.NoError(tb, reader.Collect(context.Background(), &data))

	out := map[string]spent{}

	for _, scope := range data.ScopeMetrics {
		for _, m := range scope.Metrics {
			points, ok := m.Data.(metricdata.Histogram[float64])
			if !ok || (m.Name != host.MetricSystemDuration && m.Name != host.MetricCommitDuration) {
				continue
			}

			for _, point := range points.DataPoints {
				name := "(commit)"
				if value, has := point.Attributes.Value(attribute.Key("cardinal.system.name")); has {
					name = value.AsString()
				}

				out[name] = spent{count: point.Count, sum: point.Sum}
			}
		}
	}

	return out
}

// logSystems logs the mean time a tick spent in each system between two readings, the longest
// first: where the tick phase goes.
func logSystems(tb testing.TB, before, after map[string]spent) {
	tb.Helper()

	type row struct {
		name string
		ns   float64
	}

	var (
		rows  []row
		total float64
		ticks uint64
	)

	for name, now := range after {
		then := before[name]
		if now.count == then.count {
			continue
		}

		ns := (now.sum - then.sum) * 1e9 / float64(now.count-then.count)
		rows = append(rows, row{name: name, ns: ns})
		total += ns
		ticks = max(ticks, now.count-then.count)
	}

	slices.SortFunc(rows, func(x, y row) int { return cmp.Compare(y.ns, x.ns) })

	tb.Logf("mean time per tick in the systems and the commit, over %d ticks: %.0f ns", ticks, total)

	for _, r := range rows {
		tb.Logf("  %8.0f ns  %s", r.ns, r.name)
	}
}
