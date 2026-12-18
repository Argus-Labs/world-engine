package server_test

import (
	"context"
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/attribute"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	collector "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	"google.golang.org/grpc"

	worldv2 "github.com/argus-labs/world-engine/proto/gen/go/worldengine/world/v2"
	"github.com/argus-labs/world-engine/world"
	"github.com/argus-labs/world-engine/world/journal"
	"github.com/argus-labs/world-engine/world/server"
	"github.com/argus-labs/world-engine/world/session"
	"github.com/argus-labs/world-engine/world/wire"
)

// -------------------------------------------------------------------------------------------------
// A module that makes trouble on request
// -------------------------------------------------------------------------------------------------

// Boom is a command whose system panics when it gets one: the tick aborts, and runs again without
// its commands.
type Boom struct{}

// Poison is a host-sent signal whose system panics when it gets one. A signal stays in the tick
// that runs again, so that one panics too, and the shard halts.
type Poison struct{}

// TroubleSystem panics on a Boom or a Poison.
type TroubleSystem struct {
	Booms   world.Cmds[Boom]
	Poisons world.Recv[Poison]
}

// Run implements the system.
func (s TroubleSystem) Run(world.Tick) {
	if s.Poisons.Len() > 0 {
		panic("poisoned")
	}

	s.Booms.Each(func(world.Cmd[Boom]) error { panic("boom") })
}

func troubleModule() world.ModuleDef {
	return world.Module("trouble",
		world.Command[Boom](),
		world.Signal[Poison](world.External),
		world.System(TroubleSystem{}),
	)
}

// injector is a Link that admits what a test hands it, in the next tick.
type injector struct {
	recordingLink

	queue    chan world.Input
	admitted atomic.Int64
}

func newInjector() *injector {
	return &injector{queue: make(chan world.Input, 16)}
}

func (l *injector) Admit(dst []world.Input) []world.Input {
	dst = l.recordingLink.Admit(dst)

	for {
		select {
		case in := <-l.queue:
			dst = append(dst, in)

			l.admitted.Add(1)
		default:
			return dst
		}
	}
}

// Committed implements server.Link. The embedded link expects a fixed number of replies a tick.
func (l *injector) Committed(res *world.TickResult, _ []world.Reply) {
	l.recordingLink.Committed(res, nil)
}

// -------------------------------------------------------------------------------------------------
// Reading what was collected
// -------------------------------------------------------------------------------------------------

// collected is one collection of the host's metrics, by name.
type collected map[string]metricdata.Metrics

func collect(tb testing.TB, reader *sdkmetric.ManualReader) collected {
	tb.Helper()

	var data metricdata.ResourceMetrics

	require.NoError(tb, reader.Collect(tb.Context(), &data))

	out := collected{}

	for _, scope := range data.ScopeMetrics {
		for _, m := range scope.Metrics {
			out[m.Name] = m
		}
	}

	return out
}

func attr(set attribute.Set, key string) string {
	value, _ := set.Value(attribute.Key(key))

	return value.AsString()
}

// counts returns an integer metric's value per value of the attribute key, or under "" for a
// series with no such attribute. It takes a sum or a gauge.
func (c collected) counts(tb testing.TB, name, key string) map[string]int64 {
	tb.Helper()

	m, ok := c[name]
	require.True(tb, ok, "the metric %s was not collected", name)

	out := map[string]int64{}

	switch data := m.Data.(type) {
	case metricdata.Sum[int64]:
		for _, point := range data.DataPoints {
			out[attr(point.Attributes, key)] = point.Value
		}
	case metricdata.Gauge[int64]:
		for _, point := range data.DataPoints {
			out[attr(point.Attributes, key)] = point.Value
		}
	default:
		require.FailNow(tb, "not an integer sum or gauge", "%s is a %T", name, m.Data)
	}

	return out
}

// series is one histogram series: how many values it has, and their sum.
type series struct {
	count uint64
	sum   float64
}

// histogram returns a histogram's series per value of the attribute key.
func (c collected) histogram(tb testing.TB, name, key string) map[string]series {
	tb.Helper()

	m, ok := c[name]
	require.True(tb, ok, "the metric %s was not collected", name)

	out := map[string]series{}

	switch data := m.Data.(type) {
	case metricdata.Histogram[float64]:
		for _, point := range data.DataPoints {
			out[attr(point.Attributes, key)] = series{count: point.Count, sum: point.Sum}
		}
	case metricdata.Histogram[int64]:
		for _, point := range data.DataPoints {
			out[attr(point.Attributes, key)] = series{count: point.Count, sum: float64(point.Sum)}
		}
	default:
		require.FailNow(tb, "not a histogram", "%s is a %T", name, m.Data)
	}

	return out
}

// between is what collectBetween found between two ticks.
type between struct {
	// ticks counts completed ticks. released is the last watermark the loop observed.
	ticks, released uint64
	got             collected
	// elapsed is the time since the test began.
	elapsed time.Duration
}

// collectBetween collects the metrics of the host r serves between two of its ticks, with the
// number of ticks the shard has run, which link counts, the watermark the loop has let go of, and
// the time since began.
func collectBetween(
	t *testing.T, r *running, reader *sdkmetric.ManualReader, link *recordingLink, began time.Time,
) between {
	t.Helper()

	var (
		out  between
		data metricdata.ResourceMetrics
		err  error
	)

	require.NoError(t, r.host.Between(t.Context(), func() {
		out.ticks, out.released = uint64(link.committed()), uint64(r.host.Released())
		err = reader.Collect(t.Context(), &data)
		out.elapsed = time.Since(began)
	}))
	require.NoError(t, err)

	out.got = collected{}

	for _, scope := range data.ScopeMetrics {
		for _, m := range scope.Metrics {
			out.got[m.Name] = m
		}
	}

	return out
}

// snapshotsWritten returns how many snapshot writes the host has measured so far.
func snapshotsWritten(t *testing.T, reader *sdkmetric.ManualReader) uint64 {
	t.Helper()

	data, ok := collect(t, reader)[server.MetricSnapshotDuration].Data.(metricdata.Histogram[float64])
	if !ok || len(data.DataPoints) == 0 {
		return 0
	}

	return data.DataPoints[0].Count
}

type finalCollector struct {
	collector.UnimplementedMetricsServiceServer

	last atomic.Pointer[collector.ExportMetricsServiceRequest]
}

func (c *finalCollector) Export(
	_ context.Context, req *collector.ExportMetricsServiceRequest,
) (*collector.ExportMetricsServiceResponse, error) {
	c.last.Store(req)

	return &collector.ExportMetricsServiceResponse{}, nil
}

func TestShutdownExportsSessionAndJournalMetrics(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithTimeout(t.Context(), fixtureTimeout)
	defer cancel()

	binary := buildFixture(ctx, t, t.TempDir(), "")
	listener, err := new(net.ListenConfig).Listen(ctx, "tcp", "127.0.0.1:0")
	require.NoError(t, err)

	sink := &finalCollector{}
	receiver := grpc.NewServer()
	collector.RegisterMetricsServiceServer(receiver, sink)

	t.Cleanup(receiver.Stop)
	go func() { _ = receiver.Serve(listener) }()

	// No periodic export can mask a callback removed before the final flush.
	process := runGame(ctx, t, binary, t.TempDir(), []string{
		"OTEL_EXPORTER_OTLP_METRICS_ENDPOINT=http://" + listener.Addr().String(),
		"OTEL_METRIC_EXPORT_INTERVAL=3600000",
	})
	process.serving()
	process.stop()

	report := sink.last.Load()
	require.NotNil(t, report, "no metrics exported on shutdown")

	var names []string

	for _, resource := range report.GetResourceMetrics() {
		for _, scope := range resource.GetScopeMetrics() {
			for _, m := range scope.GetMetrics() {
				names = append(names, m.GetName())
			}
		}
	}

	assert.Subset(t, names, []string{
		server.MetricTickDuration, server.MetricTickCommands, server.MetricSessions, server.MetricJournalLagTicks,
	})
}

// TestMetrics collects what a serving host exports and checks every metric the host names: that
// it is there, and that its value is what the test made happen.
func TestMetrics(t *testing.T) {
	t.Parallel()

	const (
		players       = 3
		snapshotEvery = 25
		linkAdmits    = 2
	)

	reader := sdkmetric.NewManualReader()
	meters := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))

	t.Cleanup(func() { _ = meters.Shutdown(context.Background()) })

	mods := game(players, session.Module(), troubleModule())
	link := &recordingLink{admits: linkAdmits}

	opts := options(t, t.TempDir(), mods)
	opts.MeterProvider = meters
	opts.Sessions.MaxSessions = players
	opts.SnapshotEvery = snapshotEvery
	opts.Links = []server.Link{link}
	// A tick that aborts is logged as an error, which this test causes on purpose.
	opts.Log = zerolog.Nop()

	// Every tick the shard runs is run after this, one at a time: their durations add up to less
	// than the time from here to the collection, however busy the machine.
	began := time.Now()

	r := serve(t, opts, mods)
	catalog := r.host.Catalog()

	crowd := make([]*player, players)
	links := make([]*stream, players)

	for i := range crowd {
		crowd[i] = newPlayer(t, i, r.url, catalog)

		l, err := crowd[i].open(nil)
		require.NoError(t, err)

		links[i] = l
	}

	// Commands that run, on every session.
	const hits = 40

	for range hits {
		for i, p := range crowd {
			p.hit(links[i])
		}

		time.Sleep(time.Millisecond)
	}

	// Commands that do not: a repeat, a type the shard does not have, a payload that does not
	// decode. And one that aborts its tick.
	first := crowd[0]
	first.mu.Lock()
	seq := first.seq
	first.mu.Unlock()

	require.NoError(t, links[0].sess.Send(seq, first.attackID, nil))
	require.NoError(t, links[0].sess.Send(seq+1, 999_999, nil))
	require.NoError(t, links[0].sess.Send(seq+2, first.attackID, []byte{0xff, 0xff, 0xff, 0xff}))

	boom, ok := catalog.ByName("trouble.Boom")
	require.True(t, ok)

	boomCodec, err := wire.CodecFor[Boom](catalog)
	require.NoError(t, err)
	require.NoError(t, links[0].sess.Send(seq+3, boom.ID, boomCodec.Append(nil, &Boom{})))

	// handed is how many commands were handed to a tick: the hits and the Boom.
	const handed = players*hits + 1

	// A distinct identity is refused, while replacing an existing one still works.
	extra := newPlayer(t, players, r.url, catalog)
	t.Cleanup(extra.closeIdle)

	overflow, err := extra.open(nil)
	if err == nil {
		err = overflow.ended()
	}

	require.Equal(t, connect.CodeResourceExhausted, connect.CodeOf(err))

	// A session replaced by another of its identity, once the shard has every command above: what
	// a session has sent and the shard has not yet taken is lost with it.
	require.Eventually(t, func() bool {
		stats := r.host.SessionStats()

		return stats.Admitted == handed && stats.Unknown == 1 && stats.Malformed == 1 && stats.Duplicate == 1
	}, 60*time.Second, time.Millisecond, "stats: %+v", r.host.SessionStats())

	replacement, err := crowd[1].open(nil)
	require.NoError(t, err)
	require.Error(t, links[1].ended())

	links[1] = replacement

	// Everything above has been through a tick, and a few snapshots have been written: the journal
	// writes them behind the tick loop, so they are waited for and not counted from the ticks.
	require.Eventually(t, func() bool {
		stats := r.host.SessionStats()

		return stats.Admitted == handed && stats.Unknown == 1 && stats.Malformed == 1 &&
			stats.Duplicate == 1 && stats.Superseded == 1 && link.committed() >= 4*snapshotEvery &&
			replacement.tick() > 0 && snapshotsWritten(t, reader) >= 3
	}, 60*time.Second, 5*time.Millisecond, "stats: %+v", r.host.SessionStats())

	// The metrics are collected between two ticks, with the count of ticks: every tick is in all
	// of them, or in none. Collected while the shard ticks, a tick could be in some and not yet in
	// others, and one slow tick would put the sums below out by more than any tolerance.
	at := collectBetween(t, r, reader, link, began)
	ticks, got, elapsed := at.ticks, at.got, at.elapsed

	// Durations: one value per tick, in seconds. The ticks ran one after another since began, and
	// each commit within its tick.
	tickDurations := got.histogram(t, server.MetricTickDuration, "")[""]
	commits := got.histogram(t, server.MetricCommitDuration, "")[""]

	for name, h := range map[string]series{
		server.MetricTickDuration:   tickDurations,
		server.MetricCommitDuration: commits,
	} {
		assert.Equal(t, ticks, h.count, name)
		assert.Positive(t, h.sum, name)
	}

	assert.Less(t, tickDurations.sum, elapsed.Seconds(), "the ticks took less than the time they ran in")
	assert.Less(t, commits.sum, tickDurations.sum, "the commits are part of their ticks")

	phases := got.histogram(t, server.MetricTickPhase, "world.tick.phase")
	require.Len(t, phases, 6)

	inPhases := 0.0

	for _, phase := range []string{"admit", "tick", "journal", "build", "write"} {
		assert.Equal(t, ticks, phases[phase].count, phase)
		assert.Positive(t, phases[phase].sum, phase)

		inPhases += phases[phase].sum
	}

	// The phases are the tick: they add up to its duration, but for the rounding of the sums.
	assert.InEpsilon(t, tickDurations.sum, inPhases, 1e-9, "the phases of a tick add up to the tick")

	// The sixth is no part of a tick: telling the links how far the journal is
	// durable, which happens whenever that has moved.
	// The loop does it once each time it finds the watermark moved, which a tick of its own got to:
	// one release can cover several ticks, so there are at most as many releases as ticks let go.
	require.Positive(t, at.released, "the loop let no tick go")
	require.LessOrEqual(t, at.released, ticks)

	release := phases["release"]
	assert.Positive(t, release.count)
	assert.LessOrEqual(t, release.count, at.released)
	assert.Positive(t, release.sum)

	// One series per system of the schedule, one value per tick. The tick that aborted ran its
	// systems up to the one that panicked, and then all of them again.
	systems := got.histogram(t, server.MetricSystemDuration, "world.system.name")
	shard, err := world.NewWithOptions(world.Options{}, mods...)
	require.NoError(t, err)

	want := shard.Schedule()
	require.Len(t, systems, len(want))

	inSystems := 0.0

	for _, sys := range want {
		require.Contains(t, systems, sys.Name)
		assert.InDelta(t, ticks, systems[sys.Name].count, 1, sys.Name)

		inSystems += systems[sys.Name].sum
	}

	assert.Less(t, inSystems, phases["tick"].sum, "the systems run within the shard's run of the tick")

	// Frames: one per session per tick, and one total per tick.
	perTick := got.histogram(t, server.MetricTickFrameSize, "")[""]
	assert.Equal(t, ticks, perTick.count)

	perSession := got.histogram(t, server.MetricSessionFrameSize, "")[""]
	assert.Greater(t, perSession.count, perTick.count, "three sessions get a frame each tick")
	assert.LessOrEqual(t, perSession.count, (players+1)*perTick.count)
	assert.InDelta(t, perTick.sum, perSession.sum, 0, "the frames of a tick add up to the tick's total")
	assert.Positive(t, perTick.sum)

	// Sessions.
	assert.Equal(t, map[string]int64{"": players}, got.counts(t, server.MetricSessions, ""))

	refused := got.counts(t, server.MetricSessionsRefused, "world.session.reason")
	assert.Equal(t, map[string]int64{"capacity": 1, "schema": 0}, refused)
	dropped := got.counts(t, server.MetricSessionsDropped, "world.session.reason")
	assert.Equal(t, map[string]int64{"superseded": 1, "lagged": 0, "flooded": 0}, dropped)

	// The replaced session was said goodbye to, and its stream ended one way or another.
	goodbyes := got.counts(t, server.MetricSessionGoodbyes, "world.goodbye.outcome")
	assert.Equal(t, int64(1), goodbyes["said"], "%v", goodbyes)
	assert.Equal(
		t,
		int64(1),
		goodbyes["answered"]+goodbyes["gone"]+goodbyes["unanswered"]+goodbyes["cut"]+goodbyes["unwritten"],
		"%v",
		goodbyes,
	)

	// Inputs: what ran, by where it came from, and what did not, by why.
	assert.Equal(t, map[string]int64{"": handed}, got.counts(t, server.MetricTickCommands, ""))

	admitted := got.counts(t, server.MetricInputsAdmitted, "world.input.source")
	assert.Equal(t, int64(handed), admitted["session"])
	assert.Equal(t, int64(linkAdmits*ticks), admitted["link"])
	// One Started, and a Connected for each identity: a replacement is not a new connection.
	assert.Equal(t, int64(1+players), admitted["notice"])

	rejected := got.counts(t, server.MetricInputsRejected, "world.input.reason")
	assert.Equal(t, map[string]int64{
		"duplicate": 1, "unknown": 1, "malformed": 1, "stale": 0, "rate_limited": 0, "orphaned": 0,
	}, rejected)

	// The journal: what a crash now would lose is counted in ticks, and a few snapshots were
	// written. How many ticks that is depends on the disk and on what else the machine is doing,
	// so the test holds it only to the ticks that ran.
	lag := got.counts(t, server.MetricJournalLagTicks, "")[""]
	assert.GreaterOrEqual(t, lag, int64(0))
	assert.LessOrEqual(t, lag, int64(ticks), "more ticks are not durable than ran")
	assert.GreaterOrEqual(t, got.counts(t, server.MetricJournalLagBytes, "")[""], int64(0))

	// The schedule: the loop is not far behind, and gave nothing up.
	behind := got.counts(t, server.MetricTickBehind, "")[""]
	assert.GreaterOrEqual(t, behind, int64(0))
	assert.LessOrEqual(t, behind, int64(testTickRate))
	assert.GreaterOrEqual(t, got.counts(t, server.MetricTickOverruns, "")[""], int64(0))
	assert.GreaterOrEqual(t, got.counts(t, server.MetricTickSlipped, "")[""], int64(0))

	// The Boom aborted one tick, and nothing halted the shard.
	assert.Equal(t, map[string]int64{"": 1}, got.counts(t, server.MetricTickAborts, ""))
	assert.Equal(t, map[string]int64{"recovery": 0, "live": 0},
		got.counts(t, server.MetricShardHalts, "world.halt.phase"))

	// Every metric the package names was collected, and nothing it does not name.
	named := []string{
		server.MetricTickDuration,
		server.MetricTickOverruns,
		server.MetricTickCommands,
		server.MetricTickPhase,
		server.MetricTickBehind,
		server.MetricTickSlipped,
		server.MetricTickAborts,
		server.MetricSystemDuration,
		server.MetricCommitDuration,
		server.MetricSessionFrameSize,
		server.MetricTickFrameSize,
		server.MetricSessions,
		server.MetricSessionsDropped,
		server.MetricSessionsRefused,
		server.MetricSessionGoodbyes,
		server.MetricInputsAdmitted,
		server.MetricInputsRejected,
		server.MetricJournalLagTicks,
		server.MetricJournalLagBytes,
		server.MetricSnapshotDuration,
		server.MetricSnapshotSize,
		server.MetricShardHalts,
	}

	for _, name := range named {
		assert.Contains(t, got, name)
	}

	for name := range got {
		if strings.HasPrefix(name, "world.") {
			assert.Contains(t, named, name, "a metric the package does not name")
		}
	}

	// The command that aborted its tick was answered, as every command is: the tick ran again
	// without it.
	require.Eventually(t, func() bool { return first.answers(seq+3) == 1 }, 30*time.Second, 5*time.Millisecond)
	require.Eventually(t, func() bool { return first.unanswered() == 0 }, 30*time.Second, 5*time.Millisecond)

	first.mu.Lock()
	// The Boom is answered with INTERNAL, and so is any hit that shared its tick.
	internal := first.codes[worldv2.ReplyCode_REPLY_CODE_INTERNAL]
	accepted := first.codes[worldv2.ReplyCode_REPLY_CODE_OK]
	assert.GreaterOrEqual(t, internal, 1, "%v", first.codes)
	assert.Equal(t, hits+1, internal+accepted, "%v", first.codes)
	assert.Equal(t, 1, first.codes[worldv2.ReplyCode_REPLY_CODE_UNKNOWN], "%v", first.codes)
	assert.Equal(t, 1, first.codes[worldv2.ReplyCode_REPLY_CODE_MALFORMED], "%v", first.codes)
	first.mu.Unlock()

	require.NoError(t, r.stop())

	for i, p := range crowd {
		<-links[i].done
		p.closeIdle()
	}

	// The shard has stopped, so the counts are exact now. The host records what it measured of a
	// tick's systems, commit and frames when the tick is over: nothing of a tick is lost, and
	// nothing is left over for a tick that does not come. Every tick committed once. The tick
	// that aborted ran its systems up to the one that panicked, and then all of them again.
	final := collect(t, reader)

	// Shutdown drained the journal writer. Between fences only the tick loop: a live
	// collection can see either snapshot histogram ahead of the other.
	snapshots := final.histogram(t, server.MetricSnapshotDuration, "")[""]
	assert.GreaterOrEqual(t, snapshots.count, uint64(3))
	assert.Positive(t, snapshots.sum)

	sizes := final.histogram(t, server.MetricSnapshotSize, "")[""]
	assert.Equal(t, snapshots.count, sizes.count)
	assert.Greater(t, sizes.sum/float64(sizes.count), 100.0, "a snapshot of three players is not this small")

	// This provider belongs to the caller. Future collections must not
	// keep polling the stopped shard or retain its session and journal state.
	assert.NotContains(t, final, server.MetricSessions)
	assert.NotContains(t, final, server.MetricJournalLagTicks)
	ran := final.histogram(t, server.MetricTickDuration, "")[""].count

	assert.Equal(t, uint64(link.committed()), ran)
	assert.Equal(t, ran, final.histogram(t, server.MetricCommitDuration, "")[""].count)

	perTick = final.histogram(t, server.MetricTickFrameSize, "")[""]
	perSession = final.histogram(t, server.MetricSessionFrameSize, "")[""]

	assert.Equal(t, ran, perTick.count)
	assert.InDelta(t, perTick.sum, perSession.sum, 0, "the frames of a tick add up to the tick's total")

	systems = final.histogram(t, server.MetricSystemDuration, "world.system.name")
	reran, found := uint64(1), false

	for _, sys := range want {
		assert.Equal(t, ran+reran, systems[sys.Name].count, sys.Name)

		if strings.HasSuffix(sys.Name, "TroubleSystem") {
			reran, found = 0, true
		}
	}

	assert.True(t, found, "the schedule has the system that panicked: %v", want)
}

// TestTickSpans: each tick is a span with a child for every system, one for the commit and one
// for the frames, as the first Cardinal's ticks were.
func TestTickSpans(t *testing.T) {
	t.Parallel()

	recorder := tracetest.NewSpanRecorder()
	tracers := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))

	t.Cleanup(func() { _ = tracers.Shutdown(context.Background()) })

	mods := game(1)
	link := &recordingLink{}

	opts := options(t, t.TempDir(), mods)
	opts.TracerProvider = tracers
	opts.Links = []server.Link{link}

	r := serve(t, opts, mods)

	require.Eventually(t, func() bool { return link.committed() >= 10 }, 30*time.Second, time.Millisecond)
	require.NoError(t, r.stop())

	shard, err := world.NewWithOptions(world.Options{}, mods...)
	require.NoError(t, err)

	schedule := shard.Schedule()

	// The spans of the third tick: its own, and the ones whose parent it is.
	var (
		root     sdktrace.ReadOnlySpan
		children []sdktrace.ReadOnlySpan
	)

	for _, span := range recorder.Ended() {
		if span.Name() != "world.tick" {
			continue
		}

		for _, kv := range span.Attributes() {
			if kv.Key == "world.tick.height" && kv.Value.AsInt64() == 3 {
				root = span
			}
		}
	}

	require.NotNil(t, root, "no span for tick 3")

	for _, span := range recorder.Ended() {
		if span.Parent().SpanID() == root.SpanContext().SpanID() {
			children = append(children, span)
		}
	}

	// In the order they began: every system in schedule order, the commit, the frames.
	require.Len(t, children, len(schedule)+2)

	for i, sys := range schedule {
		assert.Equal(t, sys.Name, children[i].Name())
		assert.Contains(t, children[i].Attributes(), attribute.String("world.system.name", sys.Name))
		assert.Contains(t, children[i].Attributes(), attribute.String("world.system.hook", "update"))
	}

	assert.Equal(t, "world.commit", children[len(schedule)].Name())
	assert.Equal(t, "world.events.dispatch", children[len(schedule)+1].Name())

	for i := 1; i < len(children); i++ {
		assert.False(t, children[i].StartTime().Before(children[i-1].EndTime()), "span %d overlaps the one before", i)
	}
}

// TestHaltStopsTheShardAndRecoveryGoesOn: a tick that aborts twice halts the shard: Serve returns
// an error that says so, and nothing more is served. The next start finds the halt in the
// journal, drops the tick that could not run, counts it, and serves.
func TestHaltStopsTheShardAndRecoveryGoesOn(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	mods := game(1, troubleModule())

	startOn := func() (*running, *injector, *sdkmetric.ManualReader) {
		reader := sdkmetric.NewManualReader()
		meters := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))

		t.Cleanup(func() { _ = meters.Shutdown(context.Background()) })

		link := newInjector()

		opts := options(t, dir, mods)
		opts.MeterProvider = meters
		opts.Links = []server.Link{link}
		opts.Log = zerolog.Nop() // The halt is logged as an error, and is what the test is for.

		return serve(t, opts, mods), link, reader
	}

	r, link, reader := startOn()

	p := newPlayer(t, 0, r.url, r.host.Catalog())
	l, err := p.open(nil)
	require.NoError(t, err)

	// The session has its baseline and frames before the shard halts: on a busy machine the
	// shard could otherwise halt before it had seen the session open.
	require.Eventually(t, func() bool { return link.committed() >= 20 && l.live() }, 30*time.Second, time.Millisecond)

	link.queue <- world.Input{Sender: world.HostIdentity, Body: Poison{}}

	served, stopped := r.stopped(30 * time.Second)
	require.True(t, stopped, "the shard did not stop")
	require.ErrorIs(t, served, world.ErrShardHalted)

	var halt *journal.HaltError

	require.ErrorAs(t, served, &halt)
	require.NoError(t, halt.Durable, "the halt is durable")

	halted := halt.Tick
	assert.Equal(t, link.committed()+1, halted, "the tick that halted is the one after the last that ran")

	// The session was told the shard is going away, after the frames of every tick that ran.
	requireCode(t, connect.CodeUnavailable, l.ended())
	assert.Equal(t, halted-1, l.tick())

	// The halt was counted before the collection callback was unregistered: read the counter
	// through a collection of the synchronous instruments.
	assert.Equal(t, int64(1), collect(t, reader).counts(t, server.MetricShardHalts, "world.halt.phase")["live"])

	// The link was told of everything that ran, and closed.
	calls := link.snapshot()
	assert.Equal(t, "close", calls[len(calls)-1].kind)

	p.closeIdle()

	// The next start: the halt is found, the tick is passed over, the shard serves.
	r, link, reader = startOn()

	rec := r.host.Recovery()
	require.NotNil(t, rec.Halt)
	assert.Equal(t, halted, rec.Halt.Tick)
	assert.Equal(t, halted-1, rec.Tick)

	require.Eventually(t, func() bool { return link.committed() >= halted+20 }, 30*time.Second, time.Millisecond)

	assert.Equal(t, int64(1), collect(t, reader).counts(t, server.MetricShardHalts, "world.halt.phase")["recovery"])
	require.NoError(t, r.stop())
}
