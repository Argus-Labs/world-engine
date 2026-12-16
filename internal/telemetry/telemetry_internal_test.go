package telemetry

import (
	"context"
	"errors"
	"fmt"
	"net"
	"slices"
	"sync"
	"testing"
	"time"

	sentrygo "github.com/getsentry/sentry-go"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	collmetricpb "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	colltracepb "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	"google.golang.org/grpc"
)

// TestSpanLinkLimitResolvesFromEnv verifies the span link limit resolved during provider setup
// mirrors OTEL_SPAN_LINK_COUNT_LIMIT (default 128), even when the exporter endpoint is empty.
func TestSpanLinkLimitResolvesFromEnv(t *testing.T) {
	tests := []struct {
		name     string
		envValue string
		want     int
	}{
		{name: "empty falls back to default 128", envValue: "", want: 128},
		{name: "below default", envValue: "64", want: 64},
		{name: "above default", envValue: "256", want: 256},
		{name: "invalid value falls back to default", envValue: "not-an-int", want: 128},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("OTEL_SPAN_LINK_COUNT_LIMIT", tt.envValue)
			// Disable the real exporter so setupOpenTelemetry takes the empty-endpoint path, which
			// still resolves the link limit from the same env source.
			t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "")
			t.Setenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", "")
			t.Setenv("LOG_LEVEL", "info")
			t.Setenv("LOG_FORMAT", "json")

			envCfg, err := loadEnvConfig()
			require.NoError(t, err)

			cfg, err := resolveConfig(envCfg, Options{ServiceName: "test"})
			require.NoError(t, err)

			setup, err := setupOpenTelemetry(t.Context(), cfg)
			require.NoError(t, err)
			require.Equal(t, tt.want, setup.linkLimit)
			require.NoError(t, setup.shutdown(t.Context()))
		})
	}
}

// fakeCollector is an OTLP gRPC metrics service that records the metrics it receives.
type fakeCollector struct {
	collmetricpb.UnimplementedMetricsServiceServer

	mu      sync.Mutex
	metrics []string // "<service.name>/<metric name>" per received data point series
}

func (c *fakeCollector) Export(
	_ context.Context, req *collmetricpb.ExportMetricsServiceRequest,
) (*collmetricpb.ExportMetricsServiceResponse, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	for _, rm := range req.GetResourceMetrics() {
		service := ""

		for _, attr := range rm.GetResource().GetAttributes() {
			if attr.GetKey() == "service.name" {
				service = attr.GetValue().GetStringValue()
			}
		}

		for _, sm := range rm.GetScopeMetrics() {
			for _, m := range sm.GetMetrics() {
				c.metrics = append(c.metrics, service+"/"+m.GetName())
			}
		}
	}

	return &collmetricpb.ExportMetricsServiceResponse{}, nil
}

func (c *fakeCollector) received() []string {
	c.mu.Lock()
	defer c.mu.Unlock()

	return slices.Clone(c.metrics)
}

// stalledTraceService accepts span exports and never answers them, like a collector that hangs.
type stalledTraceService struct {
	colltracepb.UnimplementedTraceServiceServer
}

func (stalledTraceService) Export(
	ctx context.Context, _ *colltracepb.ExportTraceServiceRequest,
) (*colltracepb.ExportTraceServiceResponse, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

// stalledMetricsService accepts metric exports and never answers them, like a metrics
// collector that hangs. The OTLP gRPC exporter surfaces this as a [codes.DeadlineExceeded]
// status joined with [context.DeadlineExceeded] when the shutdown ctx expires.
type stalledMetricsService struct {
	collmetricpb.UnimplementedMetricsServiceServer
}

func (stalledMetricsService) Export(
	ctx context.Context, _ *collmetricpb.ExportMetricsServiceRequest,
) (*collmetricpb.ExportMetricsServiceResponse, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

// startCollectorServer serves the given OTLP gRPC metrics and trace services on a loopback port
// and returns its host:port.
func startCollectorServer(
	t *testing.T,
	metrics collmetricpb.MetricsServiceServer,
	traces colltracepb.TraceServiceServer,
) string {
	t.Helper()

	lis, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)

	server := grpc.NewServer()
	collmetricpb.RegisterMetricsServiceServer(server, metrics)
	colltracepb.RegisterTraceServiceServer(server, traces)

	go func() { _ = server.Serve(lis) }()

	t.Cleanup(server.Stop)

	return lis.Addr().String()
}

// restoreGlobalProviders puts back the global providers New replaces once the test ends. It
// restores only what changed: re-setting a provider to itself logs a warning.
func restoreGlobalProviders(t *testing.T) {
	t.Helper()

	prevMeters, prevTracers := otel.GetMeterProvider(), otel.GetTracerProvider()

	t.Cleanup(func() {
		if otel.GetMeterProvider() != prevMeters {
			otel.SetMeterProvider(prevMeters)
		}

		if otel.GetTracerProvider() != prevTracers {
			otel.SetTracerProvider(prevTracers)
		}
	})
}

// TestNewExportsMetricsOnlyToMetricsEndpoint checks that a metric recorded through the global meter
// reaches the collector named by OTEL_EXPORTER_OTLP_METRICS_ENDPOINT, and that a collector named only
// by OTEL_EXPORTER_OTLP_ENDPOINT (the shard operator's traces-only receiver) never gets metrics.
func TestNewExportsMetricsOnlyToMetricsEndpoint(t *testing.T) {
	tests := []struct {
		name       string
		envFor     func(addr string) map[string]string
		wantMetric []string
	}{
		{
			name: "metrics endpoint receives metrics",
			envFor: func(addr string) map[string]string {
				return map[string]string{"OTEL_EXPORTER_OTLP_ENDPOINT": "", "OTEL_EXPORTER_OTLP_METRICS_ENDPOINT": addr}
			},
			wantMetric: []string{"test/test.requests"},
		},
		{
			name: "generic endpoint receives no metrics",
			envFor: func(addr string) map[string]string {
				return map[string]string{"OTEL_EXPORTER_OTLP_ENDPOINT": addr, "OTEL_EXPORTER_OTLP_METRICS_ENDPOINT": ""}
			},
			wantMetric: nil,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			collector := &fakeCollector{}
			addr := startCollectorServer(t, collector, colltracepb.UnimplementedTraceServiceServer{})

			for key, value := range tt.envFor(addr) {
				t.Setenv(key, value)
			}

			t.Setenv("LOG_LEVEL", "info")
			t.Setenv("LOG_FORMAT", "json")
			restoreGlobalProviders(t)

			tel, err := New(Options{ServiceName: "test"})
			require.NoError(t, err)
			counter, err := otel.Meter("test").Int64Counter("test.requests")
			require.NoError(t, err)
			counter.Add(t.Context(), 1)
			require.NoError(t, tel.Shutdown(t.Context())) // Flushes the final export.

			require.Equal(t, tt.wantMetric, collector.received())
		})
	}
}

// TestShutdownFlushesMetricsPastStalledTraceCollector checks that a trace collector that never
// answers cannot use up the shutdown deadline before the meter provider's final flush.
func TestShutdownFlushesMetricsPastStalledTraceCollector(t *testing.T) {
	collector := &fakeCollector{}
	addr := startCollectorServer(t, collector, stalledTraceService{})
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", addr)
	t.Setenv("OTEL_EXPORTER_OTLP_METRICS_ENDPOINT", addr)
	t.Setenv("LOG_LEVEL", "info")
	t.Setenv("LOG_FORMAT", "json")
	restoreGlobalProviders(t)

	tel, err := New(Options{ServiceName: "test"})
	require.NoError(t, err)

	_, span := otel.Tracer("test").Start(t.Context(), "stalls")
	span.End()

	counter, err := otel.Meter("test").Int64Counter("test.requests")
	require.NoError(t, err)
	counter.Add(t.Context(), 1)

	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()

	require.ErrorIs(t, tel.Shutdown(ctx), context.DeadlineExceeded) // The span flush never completes.
	require.Equal(t, []string{"test/test.requests"}, collector.received())
}

// nilUnwrapError is a leaf error implementing Unwrap() error that returns nil,
// exercising the terminal-Unwrap guard in onlyContextSentinels.
type nilUnwrapError string

func (e nilUnwrapError) Error() string { return string(e) }
func (nilUnwrapError) Unwrap() error   { return nil }

// errShutdownReal is the canonical real export failure used across the shared shutdown
// error-case table.
var errShutdownReal = errors.New("export failed: connection refused")

// shutdownErrorCases is the shared matrix of shutdown error trees exercised by both the
// Sentry integration test (TestShutdownSkipsSentryForJoinedCancellation) and the helper
// test (TestOnlyContextSentinels). sentinel reports whether onlyContextSentinels
// classifies the tree as a pure context cancellation (no Sentry event); the integration
// test inverts it into a capture count so its assertions stay distinct from the helper's
// boolean assertions.
//
// Mixed joins are the shape setup.go's concurrent shutdown naturally produces when one
// provider stalls on a canceled ctx while another fails with a real export error: the
// real error must still be captured even though a context sentinel is joined in, so
// every leaf must be checked.
var shutdownErrorCases = []struct {
	name     string
	err      error
	sentinel bool
}{
	{name: "bare Canceled", err: context.Canceled, sentinel: true},
	{name: "bare DeadlineExceeded", err: context.DeadlineExceeded, sentinel: true},
	{name: "join(Canceled)", err: errors.Join(context.Canceled), sentinel: true},
	{name: "join(DeadlineExceeded)", err: errors.Join(context.DeadlineExceeded), sentinel: true},
	{
		name:     "join(Canceled, DeadlineExceeded)",
		err:      errors.Join(context.Canceled, context.DeadlineExceeded),
		sentinel: true,
	},
	{name: "wrapped Canceled", err: fmt.Errorf("ctx: %w", context.Canceled), sentinel: true},
	{
		name:     "wrapped join(Canceled, DeadlineExceeded)",
		err:      fmt.Errorf("ctx: %w", errors.Join(context.Canceled, context.DeadlineExceeded)),
		sentinel: true,
	},

	{name: "bare real", err: errShutdownReal, sentinel: false},
	{name: "join(real)", err: errors.Join(errShutdownReal), sentinel: false},
	{name: "bare nil-unwrap real", err: nilUnwrapError("export failed"), sentinel: false},
	{
		name:     "join(Canceled, nil-unwrap real)",
		err:      errors.Join(context.Canceled, nilUnwrapError("export failed")),
		sentinel: false,
	},

	{name: "join(Canceled, real)", err: errors.Join(context.Canceled, errShutdownReal), sentinel: false},
	{name: "join(real, Canceled)", err: errors.Join(errShutdownReal, context.Canceled), sentinel: false},
	{
		name:     "join(DeadlineExceeded, real)",
		err:      errors.Join(context.DeadlineExceeded, errShutdownReal),
		sentinel: false,
	},
	{
		name:     "join(real, DeadlineExceeded)",
		err:      errors.Join(errShutdownReal, context.DeadlineExceeded),
		sentinel: false,
	},
	{
		name:     "join(Canceled, DeadlineExceeded, real)",
		err:      errors.Join(context.Canceled, context.DeadlineExceeded, errShutdownReal),
		sentinel: false,
	},
	{
		name:     "fmt.Errorf wraps join(Canceled, real)",
		err:      fmt.Errorf("otel flush: %w", errors.Join(context.Canceled, errShutdownReal)),
		sentinel: false,
	},
	{
		name:     "fmt.Errorf wraps join(real, Canceled)",
		err:      fmt.Errorf("otel flush: %w", errors.Join(errShutdownReal, context.Canceled)),
		sentinel: false,
	},
}

// TestShutdownSkipsSentryForJoinedCancellation verifies the cancellation guard in Shutdown
// sees through [errors.Join], the shape setup.go's shutdown returns. Pure context-sentinel
// trees (bare, joined, or wrapped) are skipped, while any tree containing a real error —
// including mixed joins of sentinel and real, which setup.go's concurrent shutdown
// naturally produces when one provider stalls on a canceled ctx while another fails with a
// real export error — is still captured by Sentry.
func TestShutdownSkipsSentryForJoinedCancellation(t *testing.T) {
	var captured []error

	prev := sentrygo.CurrentHub().Client()

	require.NoError(t, sentrygo.Init(sentrygo.ClientOptions{
		DisableTelemetryBuffer: true,
		BeforeSend: func(_ *sentrygo.Event, hint *sentrygo.EventHint) *sentrygo.Event {
			captured = append(captured, hint.OriginalException)
			return nil // Drop the event.
		},
	}))
	t.Cleanup(func() { sentrygo.CurrentHub().BindClient(prev) })

	for _, tc := range shutdownErrorCases {
		want := 0
		if !tc.sentinel {
			want = 1
		}

		t.Run(tc.name, func(t *testing.T) {
			captured = nil
			tel := Telemetry{shutdown: func(context.Context) error { return tc.err }}
			require.ErrorIs(t, tel.Shutdown(t.Context()), tc.err)
			require.Len(t, captured, want, tc.err.Error())
		})
	}
}

// TestShutdownSkipsSentryForStalledMetricsTimeout reproduces the pure-timeout shutdown a
// stalled metrics collector produces: the OTLP gRPC exporter returns a
// [codes.DeadlineExceeded] status joined with [context.DeadlineExceeded]. Both branches
// are cancellation sentinels, so the guard must keep it out of Sentry — the regression the
// gRPC status normalization protects against.
func TestShutdownSkipsSentryForStalledMetricsTimeout(t *testing.T) {
	var captured []error

	prev := sentrygo.CurrentHub().Client()

	require.NoError(t, sentrygo.Init(sentrygo.ClientOptions{
		DisableTelemetryBuffer: true,
		BeforeSend: func(_ *sentrygo.Event, hint *sentrygo.EventHint) *sentrygo.Event {
			captured = append(captured, hint.OriginalException)
			return nil
		},
	}))
	t.Cleanup(func() { sentrygo.CurrentHub().BindClient(prev) })

	addr := startCollectorServer(t, stalledMetricsService{}, colltracepb.UnimplementedTraceServiceServer{})
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", addr)
	t.Setenv("OTEL_EXPORTER_OTLP_METRICS_ENDPOINT", addr)
	t.Setenv("LOG_LEVEL", "info")
	t.Setenv("LOG_FORMAT", "json")
	restoreGlobalProviders(t)

	tel, err := New(Options{ServiceName: "test"})
	require.NoError(t, err)
	counter, err := otel.Meter("test").Int64Counter("test.requests")
	require.NoError(t, err)
	counter.Add(t.Context(), 1)

	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()

	_ = tel.Shutdown(ctx)

	require.Empty(t, captured, "pure-timeout shutdown must not reach Sentry")
}

// TestOnlyContextSentinels pins the behavior of the shutdown-capture guard's purity check
// directly, independent of the Sentry integration. It verifies that the helper returns
// true only when every branch of the error tree is a context sentinel, and false as soon
// as any branch is a real error — including mixed joins and wrapped variants that
// setup.go's concurrent shutdown produces.
func TestOnlyContextSentinels(t *testing.T) {
	cases := make([]struct {
		name     string
		err      error
		sentinel bool
	}, 0, len(shutdownErrorCases)+3)
	cases = append(cases, shutdownErrorCases...)

	cases = append(cases,
		struct {
			name     string
			err      error
			sentinel bool
		}{name: "nil", err: nil, sentinel: true},
		struct {
			name     string
			err      error
			sentinel bool
		}{name: "join with nil and real", err: errors.Join(nil, errShutdownReal), sentinel: false},
		struct {
			name     string
			err      error
			sentinel bool
		}{name: "join with nil and Canceled", err: errors.Join(nil, context.Canceled), sentinel: true},
	)
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.sentinel, onlyContextSentinels(tc.err))
		})
	}
}

// fakeSentryTransport records flushes without touching the network.
type fakeSentryTransport struct {
	mu      sync.Mutex
	flushes int
}

func (f *fakeSentryTransport) Configure(sentrygo.ClientOptions) {}

func (f *fakeSentryTransport) SendEvent(*sentrygo.Event) {}

func (f *fakeSentryTransport) Flush(time.Duration) bool {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.flushes++

	return true
}

func (f *fakeSentryTransport) FlushWithContext(context.Context) bool {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.flushes++

	return true
}

func (f *fakeSentryTransport) Close() {}

func (f *fakeSentryTransport) flushCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()

	return f.flushes
}

func (f *fakeSentryTransport) reset() {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.flushes = 0
}

func TestZeroValueTelemetryDoesNotPanic(t *testing.T) {
	tel := Telemetry{Logger: zerolog.Nop()}

	assert.NotPanics(t, func() {
		tel.CaptureException(t.Context(), errors.New("test"))
		require.NoError(t, tel.Shutdown(t.Context()))
	})
}

type deadlineRecordingTransport struct {
	fakeSentryTransport

	lastCtxDeadline time.Time
	hadDeadline     bool
}

func (d *deadlineRecordingTransport) FlushWithContext(ctx context.Context) bool {
	d.mu.Lock()
	d.lastCtxDeadline, d.hadDeadline = ctx.Deadline()
	d.flushes++
	d.mu.Unlock()

	return true
}

func (d *deadlineRecordingTransport) deadline() (time.Time, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()

	return d.lastCtxDeadline, d.hadDeadline
}

func TestShutdownSentryRespectsContext(t *testing.T) {
	transport := &deadlineRecordingTransport{}
	prev := sentrygo.CurrentHub().Client()

	require.NoError(t, sentrygo.Init(sentrygo.ClientOptions{
		DisableTelemetryBuffer: true,
		Transport:              transport,
	}))
	t.Cleanup(func() { sentrygo.CurrentHub().BindClient(prev) })

	t.Run("expired deadline skips flush", func(t *testing.T) {
		transport.reset()

		ctx, cancel := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
		defer cancel()

		shutdownSentry(ctx)

		assert.Zero(t, transport.flushCount())
	})

	t.Run("canceled context skips flush", func(t *testing.T) {
		transport.reset()

		ctx, cancel := context.WithCancel(t.Context())
		cancel()

		shutdownSentry(ctx)

		assert.Zero(t, transport.flushCount())
	})

	t.Run("live context bounds flush deadline", func(t *testing.T) {
		transport.reset()

		wantDeadline := time.Now().Add(200 * time.Millisecond)

		ctx, cancel := context.WithDeadline(t.Context(), wantDeadline)
		defer cancel()

		shutdownSentry(ctx)

		assert.Equal(t, 1, transport.flushCount())

		gotDeadline, hadDeadline := transport.deadline()
		assert.True(t, hadDeadline)
		assert.False(t, gotDeadline.After(wantDeadline))
	})
}

func TestRollbackShutdownBoundsDeadline(t *testing.T) {
	var (
		gotDeadline time.Time
		hadDeadline bool
	)

	start := time.Now()
	err := rollbackShutdown(20*time.Millisecond, func(ctx context.Context) error {
		gotDeadline, hadDeadline = ctx.Deadline()
		<-ctx.Done()

		return ctx.Err()
	})
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.True(t, hadDeadline)
	assert.False(t, gotDeadline.Before(start))
}

func TestNewFailureDoesNotOverwriteGlobalOtelProviders(t *testing.T) {
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "127.0.0.1:4317")
	t.Setenv("OTEL_EXPORTER_OTLP_INSECURE", "true")
	t.Setenv("OTEL_EXPORTER_OTLP_METRICS_ENDPOINT", "127.0.0.1:4317")
	t.Setenv("OTEL_EXPORTER_OTLP_METRICS_INSECURE", "true")
	t.Setenv("SENTRY_DSN", "://bad-dsn")

	prevTP := otel.GetTracerProvider()
	prevMP := otel.GetMeterProvider()

	_, err := New(Options{ServiceName: "fail-sentry"})
	require.Error(t, err)

	assert.Equal(t, prevTP, otel.GetTracerProvider(), "failed New must not install a shut-down global tracer provider")
	assert.Equal(t, prevMP, otel.GetMeterProvider(), "failed New must not install a shut-down global meter provider")
}

func TestConcurrentShutdownIsRaceFree(t *testing.T) {
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "")
	t.Setenv("OTEL_EXPORTER_OTLP_METRICS_ENDPOINT", "")
	t.Setenv("SENTRY_DSN", "")

	tel, err := New(Options{ServiceName: "concurrent-shutdown"})
	require.NoError(t, err)

	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			assert.NoError(t, tel.Shutdown(t.Context()))
		})
	}

	wg.Wait()
}
