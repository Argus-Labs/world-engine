package isc_test

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/argus-labs/world-engine/pkg/next/cardinal"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/isc"
)

// collect reads the link's metrics through an OpenTelemetry reader and returns the value of
// each, by name.
func collect(t *testing.T, reader *sdkmetric.ManualReader) map[string]float64 {
	t.Helper()

	var rm metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(context.Background(), &rm))

	out := make(map[string]float64)

	for _, scope := range rm.ScopeMetrics {
		require.Equal(t, meterName, scope.Scope.Name)

		for _, m := range scope.Metrics {
			switch data := m.Data.(type) {
			case metricdata.Gauge[int64]:
				out[m.Name] = float64(data.DataPoints[0].Value)
			case metricdata.Gauge[float64]:
				out[m.Name] = data.DataPoints[0].Value
			case metricdata.Sum[int64]:
				out[m.Name] = float64(data.DataPoints[0].Value)
			default:
				require.Failf(t, "unexpected metric data", "%s is a %T", m.Name, m.Data)
			}
		}
	}

	return out
}

// TestBackpressure posts to a shard that does not exist yet. The tick is never held up, the
// messages wait in the outbox, and the link says how many there are and how old the oldest is.
func TestBackpressure(t *testing.T) {
	t.Parallel()

	b := startBroker(t)
	js := b.admin(t)

	reader := sdkmetric.NewManualReader()
	provider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))

	east := newNode(t, b, "world.east", mail{})
	east.tune = func(o *isc.Options) { o.Meter = provider.Meter(isc.MeterName) }
	east.start()

	// West is not started: its address is fine and nothing reads it.
	west := newNode(t, b, "world.west", mail{west: true})

	posted := east.step(east.send(west, 2, 100)).Tick

	begin := time.Now()

	for range 200 {
		east.step()
	}

	// Two hundred ticks against a destination that never answers, in well under the time one
	// publish attempt is allowed: the tick does not wait for the broker.
	require.Less(t, time.Since(begin), 5*time.Second)

	east.sync()
	east.durable()
	await(t, func() bool { return east.link.Stats().PublishErrors > 0 }, "a publish to fail")

	stats := east.link.Stats()
	require.Equal(t, 2, stats.OutboxDepth)
	require.Equal(t, posted, stats.OutboxOldest)
	require.Zero(t, stats.Published)

	// The age is the shard's own time: ticks since the post, at the default twenty a second.
	age := time.Duration(east.shard.TickNum()-posted) * time.Second / cardinal.DefaultTickRate
	require.Equal(t, age, stats.OutboxAge)
	require.Greater(t, age, 9*time.Second)

	seen := collect(t, reader)
	require.InDelta(t, 2, seen["cardinal.isc.outbox.depth"], 0)
	require.InDelta(t, age.Seconds(), seen["cardinal.isc.outbox.oldest_age"], 1e-9)
	require.Positive(t, seen["cardinal.isc.outbox.publish_errors"])
	require.Contains(t, seen, "cardinal.isc.inbox.dead_letters")
	require.Contains(t, seen, "cardinal.isc.inbox.dead_letters_owed")
	require.Contains(t, seen, "cardinal.isc.outbox.parked")
	require.Contains(t, seen, "cardinal.isc.inbox.replies_not_ok")

	// The destination appears. Everything that waited goes, in order, and the gauges fall back.
	west.start()

	pump(t, func() bool { return settled(t, js, east, west) }, "the backlog to drain", east, west)
	requireCorrespondence(t, east, west)

	seen = collect(t, reader)
	require.Zero(t, seen["cardinal.isc.outbox.depth"])
	require.Zero(t, seen["cardinal.isc.outbox.oldest_age"])
	require.InDelta(t, 2, seen["cardinal.isc.outbox.published"], 0)
}
