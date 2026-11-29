package telemetry

import (
	"context"
	"time"

	sentrygo "github.com/getsentry/sentry-go"
	"github.com/rotisserie/eris"
	"go.opentelemetry.io/otel/trace"
)

const sentryFlushTimeout = 5 * time.Second

type sentryOptions struct {
	dsn         string
	environment string
	tags        map[string]string
}

// initSentry sets up Sentry using the provided options. If the DSN is empty, initialization is
// skipped.
func initSentry(opt sentryOptions) error {
	if opt.dsn == "" {
		return nil
	}

	err := sentrygo.Init(sentrygo.ClientOptions{
		Dsn:         opt.dsn,
		Environment: opt.environment,
		Tags:        opt.tags,
	})
	if err != nil {
		return eris.Wrap(err, "failed to initialize sentry")
	}

	return nil
}

// captureSentryException reports a handled error to Sentry.
func captureSentryException(ctx context.Context, err error) {
	if !sentryIsInitialized() || err == nil {
		return
	}

	sentrygo.WithScope(func(scope *sentrygo.Scope) {
		if spanCtx := trace.SpanContextFromContext(ctx); spanCtx.IsValid() {
			scope.SetTag("trace_id", spanCtx.TraceID().String())
			scope.SetTag("span_id", spanCtx.SpanID().String())
		}

		sentrygo.CaptureException(err)
	})
}

// shutdownSentry flushes buffered events with the provided timeout or context deadline.
func shutdownSentry(ctx context.Context, timeout time.Duration) {
	if !sentryIsInitialized() {
		return
	}

	t := timeout
	if dl, ok := ctx.Deadline(); ok {
		if until := time.Until(dl); until > 0 && until < t {
			t = until
		}
	}

	if t <= 0 {
		t = 1 * time.Second
	}

	sentrygo.Flush(t)
}

func sentryIsInitialized() bool {
	return sentrygo.CurrentHub().Client() != nil
}
