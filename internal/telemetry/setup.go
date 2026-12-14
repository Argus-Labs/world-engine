package telemetry

import (
	"context"
	"errors"
	"os"
	"runtime/debug"
	"sync"
	"time"

	"github.com/argus-labs/world-engine/internal/assert"
	"github.com/rotisserie/eris"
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

type otelSetup struct {
	logger    zerolog.Logger
	linkLimit int
	install   func()
	shutdown  func(context.Context) error
}

// setupOpenTelemetry constructs OpenTelemetry providers for the service without installing them
// globally until the caller invokes install(). Keeping global installation separate ensures a later
// initialization failure (such as bad Sentry config) never leaves shut-down providers registered
// process-wide. Once installed, the globals are process-wide, so a process owns one Telemetry.
//
// The resolved link limit mirrors what the tracer provider applies (OTEL_SPAN_LINK_COUNT_LIMIT,
// default 128): it is threaded out so callers that pre-cap links (world's tick span) can match
// the provider's actual limit and never build links the SDK would drop. When tracing is disabled
// (empty endpoint) no provider is constructed, but the limit is still resolved from the same env
// source so a caller that later installs its own provider reading the same env stays in sync.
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

	logger := newLogger(cfg)

	// Resolve span limits once (OTEL_SPAN_LINK_COUNT_LIMIT, default 128) and pass the same limits
	// into the tracer provider so link cappers and the SDK share one source of truth.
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
		return otelSetup{}, errors.Join(err, shutdown(ctx))
	}

	var tracerProvider *trace.TracerProvider

	if cfg.traces.Endpoint != "" {
		tracerProvider, err = newTracerProvider(ctx, res, cfg, spanLimits)
		if err != nil {
			return otelSetup{}, errors.Join(err, shutdown(ctx))
		}

		shutdownFuncs = append(shutdownFuncs, tracerProvider.Shutdown)
	}

	var meterProvider *metric.MeterProvider

	if cfg.metrics.Endpoint != "" {
		meterProvider, err = newMeterProvider(ctx, res, cfg.metrics)
		if err != nil {
			return otelSetup{}, errors.Join(err, shutdown(ctx))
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

// exporterEndpointOptions maps a resolved target onto trace exporter options. A URL endpoint is
// handed to the exporter whole so its scheme selects the transport; a bare host:port is dialed
// with TLS unless insecure.
func exporterEndpointOptions(target exporterTarget) []otlptracegrpc.Option {
	if target.isURL() {
		return []otlptracegrpc.Option{otlptracegrpc.WithEndpointURL(target.Endpoint)}
	}

	options := []otlptracegrpc.Option{otlptracegrpc.WithEndpoint(target.Endpoint)}
	if target.Insecure {
		options = append(options, otlptracegrpc.WithInsecure())
	}

	return options
}

// metricExporterEndpointOptions is exporterEndpointOptions for the metric exporter.
func metricExporterEndpointOptions(target exporterTarget) []otlpmetricgrpc.Option {
	if target.isURL() {
		return []otlpmetricgrpc.Option{otlpmetricgrpc.WithEndpointURL(target.Endpoint)}
	}

	options := []otlpmetricgrpc.Option{otlpmetricgrpc.WithEndpoint(target.Endpoint)}
	if target.Insecure {
		options = append(options, otlpmetricgrpc.WithInsecure())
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
	exporter, err := otlpmetricgrpc.New(ctx, metricExporterEndpointOptions(target)...)
	if err != nil {
		return nil, eris.Wrap(err, "failed to create OTLP metric exporter")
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
	exporter, err := otlptracegrpc.New(ctx, exporterEndpointOptions(cfg.traces)...)
	if err != nil {
		return nil, eris.Wrap(err, "failed to create OTLP trace exporter")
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
