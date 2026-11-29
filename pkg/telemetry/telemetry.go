package telemetry

import (
	"context"
	"errors"

	sentrygo "github.com/getsentry/sentry-go"
	"github.com/rotisserie/eris"
	"github.com/rs/zerolog"
	"go.opentelemetry.io/otel/trace"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type Telemetry struct {
	Logger      zerolog.Logger
	posthog     *posthogClient
	serviceName string

	// maxCommandLinks is the resolved OpenTelemetry span link limit (OTEL_SPAN_LINK_COUNT_LIMIT,
	// default 128) the tracer provider enforces. Cardinal caps tick-span links at this value so the
	// cap and the provider share one source of truth and no link is built only to be dropped.
	maxCommandLinks int

	shutdown func(context.Context) error
}

func New(opts Options) (Telemetry, error) {
	envCfg, err := loadEnvConfig()
	if err != nil {
		return Telemetry{}, eris.Wrap(err, "failed to load telemetry config")
	}

	cfg, err := resolveConfig(envCfg, opts)
	if err != nil {
		return Telemetry{}, eris.Wrap(err, "invalid telemetry options")
	}

	ctx := context.Background()

	setup, err := setupOpenTelemetry(ctx, cfg)
	if err != nil {
		return Telemetry{}, eris.Wrap(err, "failed to setup telemetry")
	}

	if err := initSentry(cfg.sentry); err != nil {
		_ = setup.shutdown(ctx)
		return Telemetry{}, eris.Wrap(err, "failed to setup sentry")
	}

	setup.install()

	var posthog *posthogClient
	if cfg.posthog.apiKey != "" {
		posthog = newPosthogClient(cfg.posthog)
	}

	return Telemetry{
		Logger:          setup.logger,
		posthog:         posthog,
		serviceName:     cfg.serviceName,
		maxCommandLinks: setup.linkLimit,
		shutdown:        setup.shutdown,
	}, nil
}

// MaxCommandLinks returns the resolved span link limit the tracer provider enforces
// (OTEL_SPAN_LINK_COUNT_LIMIT, default 128). Callers that pre-cap span links should cap at this
// value so they never build links the SDK would drop.
func (t *Telemetry) MaxCommandLinks() int {
	return t.maxCommandLinks
}

// onlyContextSentinels reports whether err is nil or every branch of its error tree
// is a context cancellation ([context.Canceled] or [context.DeadlineExceeded]) or the
// matching gRPC status ([codes.Canceled] or [codes.DeadlineExceeded]). The
// shutdown-capture guard uses this instead of [errors.Is] because [errors.Is]
// short-circuits on any sentinel branch: a real export failure joined with a context
// sentinel — the shape setup.go's concurrent shutdown produces when one provider
// stalls on a canceled ctx while another fails with a real error — would be silently
// suppressed. By walking every branch and checking only leaf nodes (where [errors.Is]
// cannot traverse further), mixed [errors.Join](sentinel, real) trees are still
// reported.
//
// A terminal [Unwrap] that returns nil (e.g. a bare [eris.New] error with no cause) is
// treated as a leaf rather than recursing into nil, so a real causeless error is not
// mistaken for an all-sentinel tree. The OTLP gRPC exporter surfaces a stalled-collector
// timeout as a [codes.DeadlineExceeded] status that does not unwrap to
// [context.DeadlineExceeded], so gRPC cancellation/deadline statuses are recognized as
// sentinel leaves to keep pure-timeout shutdowns out of Sentry.
func onlyContextSentinels(err error) bool {
	if err == nil {
		return true
	}

	if joined, ok := err.(interface{ Unwrap() []error }); ok {
		for _, e := range joined.Unwrap() {
			if !onlyContextSentinels(e) {
				return false
			}
		}

		return true
	}

	if inner, ok := err.(interface{ Unwrap() error }); ok {
		if u := inner.Unwrap(); u != nil {
			return onlyContextSentinels(u)
		}
	}
	// Leaf node: errors.Is is safe here — no further Unwrap to traverse, so it
	// checks only this node's identity or Is method against the sentinels.
	return errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) ||
		isGRPCContextCancellation(err)
}

// isGRPCContextCancellation reports whether err is a gRPC status whose code is a context
// cancellation ([codes.Canceled] or [codes.DeadlineExceeded]). [status.FromError] follows
// [errors.As] through wrappers, so an eris-wrapped gRPC status is still recognized.
func isGRPCContextCancellation(err error) bool {
	s, ok := status.FromError(err)
	if !ok {
		return false
	}

	return s.Code() == codes.Canceled || s.Code() == codes.DeadlineExceeded
}

// Shutdown gracefully shuts down the telemetry system.
func (t *Telemetry) Shutdown(ctx context.Context) error {
	var outErr error

	if t.shutdown != nil {
		err := t.shutdown(ctx)
		if !onlyContextSentinels(err) {
			t.CaptureException(ctx, err)
		}

		outErr = errors.Join(outErr, eris.Wrap(err, "otel shutdown"))
	}

	if t.posthog != nil {
		if err := t.posthog.shutdown(); err != nil {
			t.CaptureException(ctx, err)
			outErr = errors.Join(outErr, eris.Wrap(err, "posthog shutdown"))
		}
	}

	shutdownSentry(ctx)

	return outErr
}

// GetLogger returns a component-specific logger.
func (t *Telemetry) GetLogger(component string) zerolog.Logger {
	return t.Logger.With().Str("component", t.serviceName+"."+component).Logger()
}

// GetLoggerWithTrace returns a component-specific logger enriched with trace context.
func (t *Telemetry) GetLoggerWithTrace(ctx context.Context, component string) zerolog.Logger {
	span := trace.SpanFromContext(ctx)

	logger := t.Logger.With().Str("component", t.serviceName+"."+component)

	if span.IsRecording() {
		spanCtx := span.SpanContext()
		logger = logger.
			Str("trace_id", spanCtx.TraceID().String()).
			Str("span_id", spanCtx.SpanID().String())
	}

	return logger.Logger()
}

// CaptureException captures an exception and sends it to Sentry.
func (t *Telemetry) CaptureException(ctx context.Context, err error) {
	captureSentryException(ctx, err)
}

// RecoverAndFlush recovers from a panic, reports it to Sentry when initialized, and flushes
// buffered events. If repanic is true, the panic is rethrown after flushing to preserve crash
// semantics. Must be invoked directly from a defer statement so recover observes the panic.
func (t *Telemetry) RecoverAndFlush(repanic bool) {
	r := recover()
	if r == nil {
		return
	}

	if sentryIsInitialized() {
		sentrygo.CurrentHub().Recover(r)
		sentrygo.Flush(sentryFlushTimeout)
	} else if !repanic {
		t.Logger.Error().Interface("panic", r).Msg("recovered panic")
	}

	if repanic {
		panic(r)
	}
}

// CaptureEvent captures an event and sends it to PostHog.
func (t *Telemetry) CaptureEvent(ctx context.Context, event string, properties map[string]any) {
	if t.posthog == nil {
		return
	}

	if err := t.posthog.capture(ctx, event, properties); err != nil {
		// If we fail to capture the event, we still want to capture the exception.
		// We can track the error in Sentry but not cause user to fail the application.
		t.CaptureException(ctx, err)
	}
}
