package host

import (
	"context"
	"testing"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/metric/noop"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"

	"github.com/argus-labs/world-engine/pkg/next/cardinal"
)

// BenchmarkObserver measures what the host's observer adds to a tick for each system it runs: two
// readings of the clock and one value in a histogram. One iteration is one tick of a shard with
// 29 systems, which is how many the combat example has, that do nothing.
//
//   - NoExporter is a host whose process exports no metrics: the meter provider is the no-op one.
//   - SDK is a host whose metrics are collected, by an exporter or by a test's reader.
func BenchmarkObserver(b *testing.B) {
	const systems = 29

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

			o := &observer{m: m, ctx: context.Background(), live: true, systems: make([]observed, systems)}
			for i := range o.systems {
				name := string(rune('a' + i))
				o.systems[i] = observed{
					name: name,
					record: []metric.RecordOption{
						metric.WithAttributeSet(attribute.NewSet(attrSystemName.String(name))),
					},
				}
			}

			b.ReportAllocs()
			b.ResetTimer()

			for tick := range b.N {
				o.TickBegin(cardinal.TickNum(tick))

				for i := range systems {
					o.SystemBegin(i, false)
					o.SystemEnd(i, false)
				}

				o.CommitBegin()
				o.CommitEnd()
				o.TickEnd(cardinal.TickNum(tick), cardinal.TickCommitted)
			}
		})
	}
}
