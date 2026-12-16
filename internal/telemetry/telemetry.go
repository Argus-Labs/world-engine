package telemetry

import (
	"context"
	"errors"
	"fmt"

	"github.com/rs/zerolog"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type Telemetry struct {
	Logger      zerolog.Logger
	serviceName string

	shutdown func(context.Context) error
}

func New(opts Options) (Telemetry, error) {
	envCfg, err := loadEnvConfig()
	if err != nil {
		return Telemetry{}, fmt.Errorf("failed to load telemetry config: %w", err)
	}

	cfg, err := resolveConfig(envCfg, opts)
	if err != nil {
		return Telemetry{}, fmt.Errorf("invalid telemetry options: %w", err)
	}

	ctx := context.Background()

	setup, err := setupOpenTelemetry(ctx, cfg)
	if err != nil {
		return Telemetry{}, fmt.Errorf("failed to setup telemetry: %w", err)
	}

	if err := initSentry(cfg.sentry); err != nil {
		err = fmt.Errorf("failed to setup sentry: %w", err)
		if rollbackErr := rollbackShutdown(shutdownRollbackTimeout, setup.shutdown); rollbackErr != nil {
			return Telemetry{}, errors.Join(err, fmt.Errorf("rollback telemetry: %w", rollbackErr))
		}

		return Telemetry{}, err
	}

	setup.install()

	return Telemetry{
		Logger:      setup.logger,
		serviceName: cfg.serviceName,
		shutdown:    setup.shutdown,
	}, nil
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
// A terminal Unwrap that returns nil (e.g. a custom error implementing Unwrap with no
// cause) is treated as a leaf rather than recursing into nil, so a real causeless error
// is not mistaken for an all-sentinel tree. The OTLP gRPC exporter surfaces a
// stalled-collector timeout as a [codes.DeadlineExceeded] status that does not unwrap to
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
// [errors.As] through wrappers, so a wrapped gRPC status is still recognized.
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
		if err := t.shutdown(ctx); err != nil {
			if !onlyContextSentinels(err) {
				t.CaptureException(ctx, err)
			}

			outErr = errors.Join(outErr, fmt.Errorf("otel shutdown: %w", err))
		}
	}

	shutdownSentry(ctx)

	return outErr
}

// GetLogger returns a component-specific logger.
func (t *Telemetry) GetLogger(component string) zerolog.Logger {
	return t.Logger.With().Str("component", t.serviceName+"."+component).Logger()
}

// CaptureException captures an exception and sends it to Sentry.
func (t *Telemetry) CaptureException(ctx context.Context, err error) {
	captureSentryException(ctx, err)
}
