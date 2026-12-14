package telemetry

import (
	"context"
	"maps"
	"time"

	posthoggo "github.com/posthog/posthog-go"
	"go.opentelemetry.io/otel/trace"
)

type posthogOptions struct {
	apiKey         string
	distinctID     string
	baseProperties map[string]any
}

// posthogClient wraps posthog-go and attaches active OpenTelemetry trace context to events.
type posthogClient struct {
	client         posthoggo.Client
	distinctID     string
	baseProperties map[string]any
}

func newPosthogClient(opt posthogOptions) *posthogClient {
	return &posthogClient{
		client:         posthoggo.New(opt.apiKey),
		distinctID:     opt.distinctID,
		baseProperties: opt.baseProperties,
	}
}

// capture sends a PostHog capture event. If ctx contains an active span, trace identifiers are
// added to properties.
func (c *posthogClient) capture(ctx context.Context, event string, properties map[string]any) error {
	if c == nil || c.client == nil {
		return nil
	}

	mergedProperties := make(map[string]any, len(properties)+len(c.baseProperties)+2)
	maps.Copy(mergedProperties, c.baseProperties)
	maps.Copy(mergedProperties, properties)

	if spanCtx := trace.SpanContextFromContext(ctx); spanCtx.IsValid() {
		mergedProperties["trace_id"] = spanCtx.TraceID().String()
		mergedProperties["span_id"] = spanCtx.SpanID().String()
	}

	return c.client.Enqueue(posthoggo.Capture{
		DistinctId: c.distinctID,
		Timestamp:  time.Now(),
		Event:      event,
		Properties: mergedProperties,
	})
}

// shutdown closes the client and flushes queued events.
func (c *posthogClient) shutdown() error {
	if c == nil || c.client == nil {
		return nil
	}

	return c.client.Close()
}
