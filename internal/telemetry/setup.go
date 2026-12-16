package telemetry

import (
	"context"
	"errors"
	"fmt"
	"os"
	"runtime/debug"
	"sync"
	"time"

	"github.com/argus-labs/world-engine/internal/assert"
	"github.com/rs/zerolog"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/exporters/otlp/otlpmetric/otlpmetricgrpc"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracegrpc"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/resource"
	"go.opentelemetry.io/otel/sdk/trace"
	semconv "go.opentelemetry.io/otel/semconv/v1.43.0"
)

const shutdownRollbackTimeout = 5 * time.Second

type otelSetup struct {
	logger    zerolog.Logger
	linkLimit int
	install   func()
	shutdown  func(context.Context) error
}

// rollbackShutdown runs shutdown with a bounded timeout so partial-initialization rollback cannot
// hang indefinitely on an unreachable OTLP collector.
func rollbackShutdown(timeout time.Duration, shutdown func(context.Context) error) error {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	return shutdown(ctx)
}

// setupOpenTelemetry constructs OpenTelemetry providers for the service without installing them
// globally until the caller invokes install(). Keeping global installation separate ensures a later
// initialization failure (such as bad Sentry config) never leaves shut-down providers registered
// process-wide. Once installed, the globals are process-wide, so a process owns one Telemetry.
//
// The resolved link limit mirrors what the tracer provider applies (OTEL_SPAN_LINK_COUNT_LIMIT,
// default 128). When tracing is disabled (empty endpoint) no provider is constructed, but the limit
// is still resolved from the same env source.
func setupOpenTelemetry(ctx context.Context, cfg resolvedConfig) (otelSetup, error) {
	var (
		shutdownMu    sync.Mutex
		shutdownFuncs []func(context.Context) error
	)

	// Providers shut down concurrently, so an exporter stalled on an unreachable collector cannot
	// spend the deadline the others need for their final flush.
	shutdown := func(ctx context.Context) error {
		shutdownMu.Lock()
		fns := shutdownFuncs
		shutdownFuncs = nil
		shutdownMu.Unlock()

		errs := make([]error, len(fns))

		var wg sync.WaitGroup
		for i, fn := range fns {
			wg.Go(func() { errs[i] = fn(ctx) })
		}

		wg.Wait()

		return errors.Join(errs...)
	}

	rollback := func(cause error) error {
		if rollbackErr := rollbackShutdown(shutdownRollbackTimeout, shutdown); rollbackErr != nil {
			return errors.Join(cause, fmt.Errorf("rollback telemetry: %w", rollbackErr))
		}

		return cause
	}

	logger := newLogger(cfg)

	// Resolve span limits once (OTEL_SPAN_LINK_COUNT_LIMIT, default 128) and pass the same limits
	// into the tracer provider.
	spanLimits := trace.NewSpanLimits()
	linkLimit := spanLimits.LinkCountLimit

	// An empty endpoint disables its signal: that global provider stays the SDK default no-op.
	if cfg.traces.Endpoint == "" && cfg.metrics.Endpoint == "" {
		return otelSetup{
			logger:    logger,
			linkLimit: linkLimit,
			install:   func() {},
			shutdown:  shutdown,
		}, nil
	}

	res, err := newResource(cfg.serviceName)
	if err != nil {
		return otelSetup{}, rollback(err)
	}

	var tracerProvider *trace.TracerProvider

	if cfg.traces.Endpoint != "" {
		tracerProvider, err = newTracerProvider(ctx, res, cfg, spanLimits)
		if err != nil {
			return otelSetup{}, rollback(err)
		}

		shutdownFuncs = append(shutdownFuncs, tracerProvider.Shutdown)
	}

	var meterProvider *metric.MeterProvider

	if cfg.metrics.Endpoint != "" {
		meterProvider, err = newMeterProvider(ctx, res, cfg.metrics)
		if err != nil {
			return otelSetup{}, rollback(err)
		}

		shutdownFuncs = append(shutdownFuncs, meterProvider.Shutdown)
	}

	install := func() {
		// Route exporter failures through the service logger instead of OTel's own stderr logger.
		otel.SetErrorHandler(otel.ErrorHandlerFunc(func(err error) {
			logger.Warn().Err(err).Msg("opentelemetry export failed")
		}))

		if tracerProvider != nil {
			otel.SetTextMapPropagator(newPropagator())
			otel.SetTracerProvider(tracerProvider)
		}

		if meterProvider != nil {
			otel.SetMeterProvider(meterProvider)
		}
	}

	return otelSetup{
		logger:    logger,
		linkLimit: linkLimit,
		install:   install,
		shutdown:  shutdown,
	}, nil
}

func newResource(serviceName string) (*resource.Resource, error) {
	attrs := []attribute.KeyValue{semconv.ServiceName(serviceName)}
	if v := resolveServiceVersion(); v != "" {
		attrs = append(attrs, semconv.ServiceVersion(v))
	}

	return resource.Merge(resource.Default(),
		resource.NewWithAttributes(semconv.SchemaURL, attrs...))
}

// resolveServiceVersion picks the value for the service.version resource attribute.
// OTEL_SERVICE_VERSION wins; otherwise the binary's main-module version, then
// vcs.revision from build info. Empty result = attribute omitted.
func resolveServiceVersion() string {
	if v := os.Getenv("OTEL_SERVICE_VERSION"); v != "" {
		return v
	}

	info, ok := debug.ReadBuildInfo()
	if !ok {
		return ""
	}
	// "(devel)" is what the Go toolchain emits for an untagged main module;
	// treat it as no-version and fall through to vcs.revision.
	if v := info.Main.Version; v != "" && v != "(devel)" {
		return v
	}

	for _, s := range info.Settings {
		if s.Key == "vcs.revision" {
			return s.Value
		}
	}

	return ""
}

func newPropagator() propagation.TextMapPropagator {
	return propagation.NewCompositeTextMapPropagator(
		propagation.TraceContext{},
		propagation.Baggage{},
	)
}

// buildEndpointOptions maps a resolved target onto OTLP gRPC exporter options. A URL endpoint is
// handed to the exporter whole so its scheme selects the transport; a bare host:port is dialed
// with TLS unless insecure.
func buildEndpointOptions[T any](
	target exporterTarget,
	withURL func(string) T,
	withEndpoint func(string) T,
	withInsecure func() T,
) []T {
	if target.isURL() {
		return []T{withURL(target.Endpoint)}
	}

	options := []T{withEndpoint(target.Endpoint)}
	if target.Insecure {
		options = append(options, withInsecure())
	}

	return options
}

// newMeterProvider builds the SDK MeterProvider that pushes to the metrics endpoint every
// OTEL_METRIC_EXPORT_INTERVAL (default 60s), and once more on shutdown.
func newMeterProvider(
	ctx context.Context,
	res *resource.Resource,
	target exporterTarget,
) (*metric.MeterProvider, error) {
	opts := buildEndpointOptions(
		target,
		otlpmetricgrpc.WithEndpointURL,
		otlpmetricgrpc.WithEndpoint,
		otlpmetricgrpc.WithInsecure,
	)

	exporter, err := otlpmetricgrpc.New(ctx, opts...)
	if err != nil {
		return nil, fmt.Errorf("failed to create OTLP metric exporter: %w", err)
	}

	return metric.NewMeterProvider(
		metric.WithReader(metric.NewPeriodicReader(exporter)),
		metric.WithResource(res),
	), nil
}

// newTracerProvider builds the SDK TracerProvider for the resolved config and span limits.
func newTracerProvider(
	ctx context.Context,
	res *resource.Resource,
	cfg resolvedConfig,
	spanLimits trace.SpanLimits,
) (*trace.TracerProvider, error) {
	opts := buildEndpointOptions(
		cfg.traces,
		otlptracegrpc.WithEndpointURL,
		otlptracegrpc.WithEndpoint,
		otlptracegrpc.WithInsecure,
	)

	exporter, err := otlptracegrpc.New(ctx, opts...)
	if err != nil {
		return nil, fmt.Errorf("failed to create OTLP trace exporter: %w", err)
	}

	var sampler trace.Sampler

	switch cfg.traceSampleRate {
	case 1.0:
		sampler = trace.AlwaysSample()
	case 0.0:
		sampler = trace.NeverSample()
	default:
		sampler = trace.ParentBased(trace.TraceIDRatioBased(cfg.traceSampleRate))
	}

	return trace.NewTracerProvider(
		trace.WithBatcher(exporter),
		trace.WithResource(res),
		trace.WithSampler(sampler),
		trace.WithRawSpanLimits(spanLimits),
	), nil
}

// newLogger creates a logger with the validated level and format from cfg.
func newLogger(cfg resolvedConfig) zerolog.Logger {
	writer := cfg.logOutput
	if writer == nil {
		writer = os.Stdout
	}

	switch cfg.logFormat {
	case LogFormatPretty:
		writer = zerolog.ConsoleWriter{
			Out:        writer,
			TimeFormat: time.RFC3339,
		}
	case LogFormatJSON: // Write directly to the configured stream.
	case LogFormatUndefined:
		assert.That(false, "unreachable")
	}

	return zerolog.New(writer).
		Level(cfg.logLevel).
		With().
		Timestamp().
		Caller().
		Logger()
}
