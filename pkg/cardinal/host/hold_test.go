package host_test

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"

	"github.com/argus-labs/world-engine/pkg/cardinal"
	"github.com/argus-labs/world-engine/pkg/cardinal/host"
	"github.com/argus-labs/world-engine/pkg/cardinal/transport"
)

// TestDurableReplyGoesOutWhenTheJournalHasItsTick: the reply to a durable command waits for the
// journal to have its tick, and for nothing else. The journal's writer says when it has, and the
// tick loop lets the reply go then: it does not find out at the next tick, which on a shard that
// ticks twice a second would make every such reply half a second late. The reply to a command
// that is not durable waits for nothing: it is in its tick's frame, and is not counted as held.
func TestDurableReplyGoesOutWhenTheJournalHasItsTick(t *testing.T) {
	t.Parallel()

	const (
		// rate is the ticks per second: half a second lies between two ticks.
		rate  = 2
		ticks = 8
	)

	reader := sdkmetric.NewManualReader()
	meters := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))

	t.Cleanup(func() { _ = meters.Shutdown(context.Background()) })

	mods := game(1, transport.Module(), vaultModule(cardinal.Durable()))

	opts := options(t, t.TempDir(), mods)
	opts.TickRate = rate
	opts.MeterProvider = meters

	r := serve(t, opts, mods)

	alice := newCaller(t, 0, r.host.Catalog()).connect(r.url)

	// A hit and a deposit a tick. The deposit is answered once the journal has the tick that ran
	// it, and the reply is with the client long before the tick after that one.
	var waited []time.Duration

	for i := range ticks {
		seq := uint64(2*i + 1)

		sent := time.Now()

		// The hit goes first: it runs in the deposit's tick or in the one before it, so its reply,
		// which is in that tick's frame, is there when the deposit's is.
		alice.hit(seq)
		alice.deposit(seq+1, int64(i))

		reply := alice.reply(seq + 1)

		waited = append(waited, time.Since(sent))

		require.Equal(t, codeOK, reply.Code)
		require.NotZero(t, reply.Tick, "the reply to a durable command comes in a reply batch")
		require.True(t, alice.answered(seq), "the reply to the hit did not come with its tick's frame")
		require.Zero(t, alice.reply(seq).Tick, "a reply of a frame")
	}

	// Each deposit's reply was held once, and no hit's was.
	require.Eventually(t, func() bool { return r.host.SessionStats().RepliesReleased == ticks },
		30*time.Second, time.Millisecond)

	stats := r.host.SessionStats()
	require.Equal(t, uint64(ticks), stats.RepliesHeld, "%+v", stats)

	var held series

	require.Eventually(t, func() bool {
		held = collect(t, reader).histogram(t, host.MetricRepliesHeld, "")[""]

		return held.count == ticks
	}, 30*time.Second, 5*time.Millisecond, "the held replies were measured %d times", held.count)

	// One write and one sync of a few hundred bytes: milliseconds on any disk. Half a tick is a
	// hundred times that, and half of what waiting for the next tick would cost.
	mean := held.sum / float64(held.count)
	assert.Less(t, mean, 0.5/rate, "a durable reply was held for %.0f ms on average", mean*1000)

	// The same from where the client stands: a command waits for the next tick, which is at most
	// one interval away, and then for the journal. If its reply waited for the tick after that
	// too, none would come back in less than an interval.
	fast := 0

	for _, d := range waited {
		if d < time.Second/rate {
			fast++
		}
	}

	assert.Positive(t, fast, "no durable reply came back within a tick's interval: %v", waited)

	require.NoError(t, r.stop())
}
