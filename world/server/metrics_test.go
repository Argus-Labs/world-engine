package server_test

import (
	"context"
	"net"
	"os"
	"os/exec"
	"strings"
	"sync/atomic"
	"syscall"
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

	worldv3 "github.com/argus-labs/world-engine/proto/gen/go/worldengine/world/v3"
	"github.com/argus-labs/world-engine/world"
	"github.com/argus-labs/world-engine/world/server"
)

// injector is a Link that admits what a test hands it, in the next tick.
type injector struct {
	recordingLink

	queue    chan injectedInput
	admitted atomic.Int64
}

type injectedInput struct {
	item  world.InputItem
	msgID string
}

func newInjector() *injector {
	return &injector{queue: make(chan injectedInput, 16)}
}

func (l *injector) Admit(dst []world.InputItem) ([]world.InputItem, []string) {
	dst, _ = l.recordingLink.Admit(dst)

	var ids []string

	for {
		select {
		case in := <-l.queue:
			dst = append(dst, in.item)
			if in.msgID != "" {
				ids = append(ids, in.msgID)
			}

			l.admitted.Add(1)
		default:
			return dst, ids
		}
	}
}

// Committed implements server.Link. The embedded link expects a fixed number of replies a tick.
func (l *injector) Committed(res *world.TickResult, _ []world.Reply) []world.OutboxID {
	return l.recordingLink.Committed(res, nil)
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
	ticks, released uint64
	got             collected
	elapsed         time.Duration
}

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

// TestShutdownExportsSessionAndSnapshotMetrics verifies that a standalone host process exports
// observable session and snapshot metrics during its final OTLP flush on SIGTERM.
func TestShutdownExportsSessionAndSnapshotMetrics(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()

	listener, err := new(net.ListenConfig).Listen(ctx, "tcp", "127.0.0.1:0")
	require.NoError(t, err)

	sink := &finalCollector{}
	receiver := grpc.NewServer()
	collector.RegisterMetricsServiceServer(receiver, sink)

	t.Cleanup(receiver.Stop)
	go func() { _ = receiver.Serve(listener) }()

	exe, err := os.Executable()
	require.NoError(t, err)

	out := &childLog{serving: make(chan started, 1)}
	cmd := exec.CommandContext(ctx, exe)
	cmd.Env = []string{
		childEnv + "=1",
		"WORLD_PROJECT=test",
		"WORLD_SHARD_ID=otel",
		"WORLD_TICK_RATE=100",
		"WORLD_SNAPSHOT_DIR=" + t.TempDir(),
		"WORLD_SNAPSHOT_RATE=20",
		"WORLD_AUTH_MODE=DEV",
		"OTEL_EXPORTER_OTLP_METRICS_ENDPOINT=http://" + listener.Addr().String(),
		"OTEL_METRIC_EXPORT_INTERVAL=3600000",
		"SENTRY_DSN=",
		"POSTHOG_API_KEY=",
		"LOG_FORMAT=json",
		"LOG_LEVEL=info",
	}
	cmd.Stdout, cmd.Stderr = out, out

	stdin, err := cmd.StdinPipe()
	require.NoError(t, err)

	defer func() { _ = stdin.Close() }()

	require.NoError(t, cmd.Start())

	var waitErr error

	exited := make(chan struct{})

	go func() {
		waitErr = cmd.Wait()

		close(exited)
	}()

	t.Cleanup(func() {
		_ = cmd.Process.Kill()

		<-exited

		if t.Failed() {
			t.Logf("child output:\n%s", out.text())
		}
	})

	select {
	case <-out.serving:
	case <-exited:
		require.FailNow(t, "child exited before serving", "%v\n%s", waitErr, out.text())
	case <-ctx.Done():
		require.FailNow(t, "child did not serve in time", "%s", out.text())
	}

	require.NoError(t, cmd.Process.Signal(syscall.SIGTERM))
	<-exited
	require.NoError(t, waitErr)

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
		server.MetricTickDuration,
		server.MetricTickCommands,
		server.MetricSessions,
		server.MetricSnapshotLagTicks,
	})
}

// TestMetrics collects what a serving host exports and checks every metric the host names: that
// it is there, and that its value is what the test made happen.
func TestMetrics(t *testing.T) {
	t.Parallel()

	const (
		players      = 3
		snapshotRate = 25
		linkAdmits   = 2
	)

	reader := sdkmetric.NewManualReader()
	meters := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))

	t.Cleanup(func() { _ = meters.Shutdown(context.Background()) })

	factory := game(players, withSignals)
	link := &recordingLink{admits: linkAdmits}

	opts := options(t, t.TempDir(), factory)
	opts.MeterProvider = meters
	opts.Sessions.MaxSessions = players
	opts.SnapshotRate = snapshotRate
	opts.Links = []server.Link{link}
	opts.Log = zerolog.Nop()

	began := time.Now()

	r := serve(t, opts, factory)
	catalog := r.host.Catalog()

	crowd := make([]*player, players)
	links := make([]*stream, players)

	for i := range crowd {
		crowd[i] = newPlayer(t, i, r.url, catalog)

		l, err := crowd[i].open(nil)
		require.NoError(t, err)

		links[i] = l
	}

	const hits = 40

	for range hits {
		for i, p := range crowd {
			p.hit(links[i])
		}

		time.Sleep(time.Millisecond)
	}

	// Commands that do not run: a repeat, an unknown type ID, and a malformed payload.
	first := crowd[0]
	first.mu.Lock()
	seq := first.seq
	first.mu.Unlock()

	require.NoError(t, links[0].sess.Send(seq, first.attackID, nil))
	require.NoError(t, links[0].sess.Send(seq+1, 999_999, nil))
	require.NoError(t, links[0].sess.Send(seq+2, first.attackID, []byte{0xff, 0xff, 0xff, 0xff}))

	const handed = players * hits

	// A distinct identity is refused once capacity is full.
	extra := newPlayer(t, players, r.url, catalog)
	t.Cleanup(extra.closeIdle)

	overflow, err := extra.open(nil)
	if err == nil {
		err = overflow.ended()
	}

	require.Equal(t, connect.CodeResourceExhausted, connect.CodeOf(err))

	require.Eventually(t, func() bool {
		stats := r.host.SessionStats()

		return stats.Admitted == handed && stats.Unknown == 1 && stats.Malformed == 1 && stats.Duplicate == 1
	}, 60*time.Second, time.Millisecond, "stats: %+v", r.host.SessionStats())

	// Replace one session with a second session for the same identity.
	replacement, err := crowd[1].open(nil)
	require.NoError(t, err)
	require.Error(t, links[1].ended())

	links[1] = replacement

	require.Eventually(t, func() bool {
		stats := r.host.SessionStats()

		return stats.Admitted == handed && stats.Unknown == 1 && stats.Malformed == 1 &&
			stats.Duplicate == 1 && stats.Superseded == 1 && link.committed() >= 4*snapshotRate &&
			replacement.tick() > 0 && snapshotsWritten(t, reader) >= 3
	}, 60*time.Second, 5*time.Millisecond, "stats: %+v", r.host.SessionStats())

	at := collectBetween(t, r, reader, link, began)
	ticks, got, elapsed := at.ticks, at.got, at.elapsed

	// Durations: one value per tick, in seconds.
	tickDurations := got.histogram(t, server.MetricTickDuration, "")[""]
	commits := got.histogram(t, server.MetricCommitDuration, "")[""]

	for name, h := range map[string]series{
		server.MetricTickDuration:   tickDurations,
		server.MetricCommitDuration: commits,
	} {
		assert.Equal(t, ticks, h.count, name)
		assert.Positive(t, h.sum, name)
	}

	assert.Less(t, tickDurations.sum, elapsed.Seconds())
	assert.Less(t, commits.sum, tickDurations.sum)

	phases := got.histogram(t, server.MetricTickPhase, "world.tick.phase")
	require.Len(t, phases, 6)

	inPhases := 0.0

	for _, phase := range []string{"admit", "tick", "build", "write", "snapshot"} {
		assert.Equal(t, ticks, phases[phase].count, phase)
		assert.GreaterOrEqual(t, phases[phase].sum, 0.0, phase)

		inPhases += phases[phase].sum
	}

	assert.InEpsilon(t, tickDurations.sum, inPhases, 1e-9, "the five tick phases add up to the tick")

	// The sixth is release (notifying links when snapshot durability moves).
	require.Positive(t, at.released, "the loop let no tick go")
	require.LessOrEqual(t, at.released, ticks)

	release := phases["release"]
	assert.Positive(t, release.count)
	assert.LessOrEqual(t, release.count, at.released)
	assert.Positive(t, release.sum)

	// Game-defined ctx.Phase durations.
	gamePhases := got.histogram(t, server.MetricPhaseDuration, "world.phase.name")
	require.Len(t, gamePhases, 3)

	for _, name := range []string{"combat", "attacks", "movement"} {
		require.Contains(t, gamePhases, name)
		assert.Equal(t, ticks, gamePhases[name].count, name)
		assert.Positive(t, gamePhases[name].sum, name)
	}

	// Snapshot encode + write metrics.
	encodes := got.histogram(t, server.MetricSnapshotEncodeDuration, "")[""]
	assert.GreaterOrEqual(t, encodes.count, uint64(3))
	assert.Positive(t, encodes.sum)

	// Frames: one per session per tick, and one total per tick.
	perTick := got.histogram(t, server.MetricTickFrameSize, "")[""]
	assert.Equal(t, ticks, perTick.count)

	perSession := got.histogram(t, server.MetricSessionFrameSize, "")[""]
	assert.Greater(t, perSession.count, perTick.count)
	assert.LessOrEqual(t, perSession.count, (players+1)*perTick.count)
	assert.InDelta(t, perTick.sum, perSession.sum, 0)
	assert.Positive(t, perTick.sum)

	// Sessions.
	assert.Equal(t, map[string]int64{"": players}, got.counts(t, server.MetricSessions, ""))

	refused := got.counts(t, server.MetricSessionsRefused, "world.session.reason")
	assert.Equal(t, map[string]int64{"capacity": 1, "schema": 0}, refused)
	dropped := got.counts(t, server.MetricSessionsDropped, "world.session.reason")
	assert.Equal(t, map[string]int64{"superseded": 1, "lagged": 0, "flooded": 0}, dropped)

	goodbyes := got.counts(t, server.MetricSessionGoodbyes, "world.goodbye.outcome")
	assert.Equal(t, int64(1), goodbyes["said"], "%v", goodbyes)
	assert.Equal(
		t,
		int64(1),
		goodbyes["answered"]+goodbyes["gone"]+goodbyes["unanswered"]+goodbyes["cut"]+goodbyes["unwritten"],
		"%v",
		goodbyes,
	)

	// Inputs: sessions, links, notices (one Connected per player).
	assert.Equal(t, map[string]int64{"": handed}, got.counts(t, server.MetricTickCommands, ""))

	admitted := got.counts(t, server.MetricInputsAdmitted, "world.input.source")
	assert.Equal(t, int64(handed), admitted["session"])
	assert.Equal(t, int64(linkAdmits*ticks), admitted["link"])
	assert.Equal(t, int64(players), admitted["notice"])

	rejected := got.counts(t, server.MetricInputsRejected, "world.input.reason")
	assert.Equal(t, map[string]int64{
		"duplicate": 1, "unknown": 1, "malformed": 1, "stale": 0, "rate_limited": 0, "orphaned": 0,
	}, rejected)

	// Snapshot lag & schedule.
	lag := got.counts(t, server.MetricSnapshotLagTicks, "")[""]
	assert.GreaterOrEqual(t, lag, int64(0))
	assert.LessOrEqual(t, lag, int64(ticks))

	behind := got.counts(t, server.MetricTickBehind, "")[""]
	assert.GreaterOrEqual(t, behind, int64(0))
	assert.LessOrEqual(t, behind, int64(testTickRate))
	assert.GreaterOrEqual(t, got.counts(t, server.MetricTickOverruns, "")[""], int64(0))
	assert.GreaterOrEqual(t, got.counts(t, server.MetricTickSlipped, "")[""], int64(0))

	// Zero halts on a healthy shard.
	assert.Equal(t, map[string]int64{"panic": 0, "snapshot": 0, "crash_loop": 0},
		got.counts(t, server.MetricShardHalts, "world.halt.reason"))

	// Every metric the package names was collected, and nothing it does not name.
	named := []string{
		server.MetricTickDuration,
		server.MetricTickOverruns,
		server.MetricTickCommands,
		server.MetricTickPhase,
		server.MetricTickBehind,
		server.MetricTickSlipped,
		server.MetricPhaseDuration,
		server.MetricCommitDuration,
		server.MetricSessionFrameSize,
		server.MetricTickFrameSize,
		server.MetricSessions,
		server.MetricSessionsDropped,
		server.MetricSessionsRefused,
		server.MetricSessionGoodbyes,
		server.MetricInputsAdmitted,
		server.MetricInputsRejected,
		server.MetricSnapshotLagTicks,
		server.MetricSnapshotEncodeDuration,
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

	require.Eventually(t, func() bool { return first.unanswered() == 0 }, 30*time.Second, 5*time.Millisecond)

	first.mu.Lock()
	assert.Equal(t, hits, first.codes[worldv3.ReplyCode_REPLY_CODE_OK], "%v", first.codes)
	assert.Equal(t, 1, first.codes[worldv3.ReplyCode_REPLY_CODE_UNKNOWN], "%v", first.codes)
	assert.Equal(t, 1, first.codes[worldv3.ReplyCode_REPLY_CODE_MALFORMED], "%v", first.codes)
	first.mu.Unlock()

	require.NoError(t, r.stop())

	for i, p := range crowd {
		<-links[i].done
		p.closeIdle()
	}

	final := collect(t, reader)

	snapshots := final.histogram(t, server.MetricSnapshotDuration, "")[""]
	assert.GreaterOrEqual(t, snapshots.count, uint64(3))
	assert.Positive(t, snapshots.sum)

	sizes := final.histogram(t, server.MetricSnapshotSize, "")[""]
	assert.Equal(t, snapshots.count, sizes.count)
	assert.Greater(t, sizes.sum/float64(sizes.count), 50.0)

	// Observable callbacks were unregistered when Serve returned on a caller-provided meter.
	assert.NotContains(t, final, server.MetricSessions)
	assert.NotContains(t, final, server.MetricSnapshotLagTicks)

	ran := final.histogram(t, server.MetricTickDuration, "")[""].count
	assert.Equal(t, uint64(link.committed()), ran)
	assert.Equal(t, ran, final.histogram(t, server.MetricCommitDuration, "")[""].count)
}

// TestTickSpans: each tick is a span with nested ctx.Phase children (combat -> attacks, movement),
// world.commit, world.events.dispatch, and (on snapshot ticks) world.snapshot.encode.
func TestTickSpans(t *testing.T) {
	t.Parallel()

	recorder := tracetest.NewSpanRecorder()
	tracers := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))

	t.Cleanup(func() { _ = tracers.Shutdown(context.Background()) })

	factory := game(1)
	link := &recordingLink{}

	opts := options(t, t.TempDir(), factory)
	opts.TracerProvider = tracers
	opts.SnapshotRate = 3 // Tick 3 takes a snapshot, emitting world.snapshot.encode.
	opts.Links = []server.Link{link}

	r := serve(t, opts, factory)

	require.Eventually(t, func() bool { return link.committed() >= 10 }, 30*time.Second, time.Millisecond)
	require.NoError(t, r.stop())

	var root sdktrace.ReadOnlySpan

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

	var children []sdktrace.ReadOnlySpan

	for _, span := range recorder.Ended() {
		if span.Parent().SpanID() == root.SpanContext().SpanID() {
			children = append(children, span)
		}
	}

	// Direct children of tick 3: combat, movement, world.commit, world.events.dispatch, world.snapshot.encode.
	require.Len(t, children, 5)
	assert.Equal(t, "combat", children[0].Name())
	assert.Contains(t, children[0].Attributes(), attribute.String("world.phase.name", "combat"))
	assert.Equal(t, "movement", children[1].Name())
	assert.Contains(t, children[1].Attributes(), attribute.String("world.phase.name", "movement"))
	assert.Equal(t, "world.commit", children[2].Name())
	assert.Equal(t, "world.events.dispatch", children[3].Name())
	assert.Equal(t, "world.snapshot.encode", children[4].Name())

	for i := 1; i < len(children); i++ {
		assert.False(t, children[i].StartTime().Before(children[i-1].EndTime()), "span %d overlaps the one before", i)
	}

	// Nested phase "attacks" is a child of "combat".
	var nested []sdktrace.ReadOnlySpan

	for _, span := range recorder.Ended() {
		if span.Parent().SpanID() == children[0].SpanContext().SpanID() {
			nested = append(nested, span)
		}
	}

	require.Len(t, nested, 1)
	assert.Equal(t, "attacks", nested[0].Name())
	assert.Contains(t, nested[0].Attributes(), attribute.String("world.phase.name", "attacks"))
}
