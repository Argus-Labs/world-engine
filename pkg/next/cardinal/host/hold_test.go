package host_test

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"

	"github.com/argus-labs/world-engine/pkg/next/cardinal/host"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/transport"
)

// TestFramesGoOutWhenTheJournalHasTheirTick: the frames of a tick wait for the journal to have
// the tick, and for nothing else. The journal's writer says when it has, and the tick loop lets
// the frames go then: it does not find out at the next tick, which on a shard that ticks twice a
// second would make every reply half a second late.
func TestFramesGoOutWhenTheJournalHasTheirTick(t *testing.T) {
	t.Parallel()

	const (
		// rate is the ticks per second: half a second lies between two ticks.
		rate  = 2
		ticks = 8
	)

	reader := sdkmetric.NewManualReader()
	meters := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))

	t.Cleanup(func() { _ = meters.Shutdown(context.Background()) })

	mods := game(1, transport.Module())

	opts := options(t, t.TempDir(), mods)
	opts.TickRate = rate
	opts.MeterProvider = meters

	r := serve(t, opts, mods)

	p := newPlayer(t, 0, r.url, r.host.Catalog())
	t.Cleanup(p.closeIdle)

	l, err := p.open(nil)
	require.NoError(t, err)

	// A command is answered in the tick that ran it, and the reply is with the client long before
	// the tick after that one.
	require.Eventually(t, l.live, 30*time.Second, time.Millisecond)

	var waited []time.Duration

	for range ticks {
		sent := time.Now()

		p.hit(l)
		require.Eventually(t, func() bool { return p.unanswered() == 0 }, 30*time.Second, time.Millisecond)

		waited = append(waited, time.Since(sent))
	}

	held := collect(t, reader).histogram(t, host.MetricFramesHeld, "")[""]
	require.GreaterOrEqual(t, held.count, uint64(ticks))

	// One write and one sync of a few hundred bytes: milliseconds on any disk. Half a tick is a
	// hundred times that, and half of what waiting for the next tick would cost.
	mean := held.sum / float64(held.count)
	assert.Less(t, mean, 0.5/rate, "a tick's frames were held for %.0f ms on average", mean*1000)

	// The same from where the client stands: a command waits for the next tick, which is at most
	// one interval away, and then for the journal. If its reply waited for the tick after that
	// too, none would come back in less than an interval.
	fast := 0

	for _, d := range waited {
		if d < time.Second/rate {
			fast++
		}
	}

	assert.Positive(t, fast, "no reply came back within a tick's interval: %v", waited)

	require.NoError(t, r.stop())
}
