package host_test

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"

	"github.com/argus-labs/world-engine/pkg/cardinal"
	"github.com/argus-labs/world-engine/pkg/cardinal/host"
	"github.com/argus-labs/world-engine/pkg/cardinal/journal"
	"github.com/argus-labs/world-engine/pkg/cardinal/transport"
)

// slowSync is a journal storage whose syncs of the log take a set while, as a slow disk's do,
// whatever the disk under the test does: the test measures how long replies wait for a sync. It
// does not sync the file: no process of the test is killed, so nothing needs it synced.
type slowSync struct {
	journal.Storage

	delay time.Duration
}

// SyncSegment implements journal.Storage.
func (s slowSync) SyncSegment(context.Context, uint64) error {
	time.Sleep(s.delay)

	return nil
}

// TestDurableReplyGoesOutWhenTheJournalHasItsTick: the reply to a durable command waits for the
// journal to have its tick, and for nothing else. A tick is durable once its commit record is,
// which goes to storage with the next tick's record: the reply waits up to about a tick interval
// and that batch's sync. The journal's writer says when it has synced, and the tick loop lets the
// reply go then: it does not find out at the boundary after, which on a shard that ticks twice a
// second would make every such reply half a second later still. The reply to a command that is
// not durable waits for nothing: it is in its tick's frame, and is not counted as held.
func TestDurableReplyGoesOutWhenTheJournalHasItsTick(t *testing.T) {
	t.Parallel()

	const (
		// rate is the ticks per second: half a second lies between two ticks.
		rate     = 2
		interval = time.Second / rate
		ticks    = 8
		// sync is how long a sync takes: a tenth of an interval, long enough that only the
		// writer, and not the next boundary, can tell the loop in time.
		sync = interval / 10
	)

	reader := sdkmetric.NewManualReader()
	meters := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))

	t.Cleanup(func() { _ = meters.Shutdown(context.Background()) })

	// A slow tick: the writer takes each tick's record before the tick commits, and the tick's
	// commit record waits for the next tick's batch, as a heavy tick's does. A light tick's can
	// still catch its own record's batch, and its reply goes sooner.
	mods := game(1, transport.Module(), vaultModule(cardinal.Durable()),
		cardinal.Module("slow", cardinal.System[SlowTick]()))

	opts := options(t, t.TempDir(), mods)
	opts.TickRate = rate
	opts.MeterProvider = meters
	opts.WrapStorage = func(inner journal.Storage) journal.Storage { return slowSync{inner, sync} }

	r := serve(t, opts, mods)

	alice := newCaller(t, 0, r.host.Catalog()).connect(r.url)

	// A hit and a deposit a tick. The deposit is answered once the journal has the tick that ran
	// it; the hit with the tick's frame.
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

	// An interval and a sync, less the tick. Replies let go at the boundary after the sync would
	// have waited two intervals.
	mean := time.Duration(held.sum / float64(held.count) * float64(time.Second))
	t.Logf("a durable reply was held for %s on average, a tick interval being %s", mean, interval)
	assert.Less(t, mean, interval*3/2, "a durable reply was held for %s on average", mean)

	// The same from where the client stands. Each deposit but the first is sent when the reply to
	// the one before comes back, just after a boundary: it waits nearly an interval for the next
	// boundary, then an interval for the one at which its tick's commit record goes to storage,
	// and the sync. Two intervals and a sync; three if its reply also waited for the boundary
	// after the sync.
	slices.Sort(waited)

	median := waited[len(waited)/2]
	assert.Less(t, median, interval*5/2, "the replies came back after %v", waited)

	require.NoError(t, r.stop())
}
