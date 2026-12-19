package server

import (
	"testing"

	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/metric/noop"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"

	"github.com/argus-labs/world-engine/world"
)

// BenchmarkObserver measures what the host's observer adds to a tick for each phase it runs: two
// readings of the clock and one value in a histogram.
//
//   - NoExporter is a host whose process exports no metrics: the meter provider is the no-op one.
//   - SDK is a host whose metrics are collected, by an exporter or by a test's reader.
func BenchmarkObserver(b *testing.B) {
	phaseNames := []string{"input", "combat", "attacks", "movement", "physics", "timers", "cleanup"}

	for _, c := range []struct {
		name   string
		meters func() metric.MeterProvider
	}{
		{"NoExporter", func() metric.MeterProvider { return noop.NewMeterProvider() }},
		{"SDK", func() metric.MeterProvider {
			return sdkmetric.NewMeterProvider(sdkmetric.WithReader(sdkmetric.NewManualReader()))
		}},
	} {
		b.Run(c.name, func(b *testing.B) {
			m, err := newMetrics(c.meters(), nil)
			if err != nil {
				b.Fatal(err)
			}

			o := newObserver(m)
			o.ctx = b.Context()
			o.live = true

			b.ReportAllocs()
			b.ResetTimer()

			for tick := range b.N {
				o.TickBegin(world.TickNum(tick))

				for _, name := range phaseNames {
					o.PhaseBegin(name)
					o.PhaseEnd(name)
				}

				o.CommitBegin()
				o.CommitEnd()
				o.TickEnd(world.TickNum(tick), world.TickCommitted)
				o.flush()
			}
		})
	}
}
