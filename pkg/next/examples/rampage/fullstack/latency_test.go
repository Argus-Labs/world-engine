package fullstack_test

import (
	"math/rand/v2"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/pkg/next/examples/rampage/arena"
)

// TestCommandLatency measures, from where a client stands, how long a command waits for its
// reply: the shard binary at Tier S with a file journal that syncs every batch, four clients over
// the real transport, each sending a command at moments that have nothing to do with the shard's
// ticks. A command waits for the next tick, which at twenty ticks a second is anything up to
// fifty milliseconds, then for the tick, and then, on a shard that holds its frames until the
// journal has the tick, for the journal: the tick's commit record goes to storage with the next
// tick's record, so up to about another tick interval and a sync.
//
// It is a measurement and checks nothing but that every command was answered: it runs when
// FULLSTACK_LATENCY_SECONDS says for how long. The journal is in the temporary directory, so run
// it with TMPDIR on the disk the numbers are wanted for. FULLSTACK_TICK_RATE sets the tick rate.
func TestCommandLatency(t *testing.T) {
	seconds := envInt(t, "FULLSTACK_LATENCY_SECONDS", 0)
	if seconds == 0 {
		t.Skip("a measurement: FULLSTACK_LATENCY_SECONDS says for how many seconds it runs")
	}

	const (
		clients = 4
		// between is the longest a client waits between two commands. It is not a multiple of a
		// tick's interval at any rate the test is run at, so the commands arrive at every moment
		// of an interval alike.
		between = 73 * time.Millisecond
	)

	s := setup{
		tickRate: envInt(t, "FULLSTACK_TICK_RATE", 20),
		seats:    clients, mobs: 200, runTicks: 1 << 20, snapshotRate: 600,
	}

	_, catalog := s.build(t)
	dir := t.TempDir()

	srv, start := serve(t, s, dir)

	f := &field{catalog: catalog, orders: newOrders(t, catalog), players: clients, calm: true}
	f.url.Store(&start.url)

	players := make([]*player, clients)
	streams := make([]*stream, clients)

	for i := range players {
		p := newPlayer(t, f, i)
		p.timed = true
		players[i] = p

		t.Cleanup(p.closeIdle)

		l, err := p.open(nil)
		require.NoError(t, err)

		streams[i] = l
	}

	for i, l := range streams {
		require.Eventually(t, l.live, time.Minute, time.Millisecond, "player %d has no frames", i)
	}

	// A second for the heroes to be seated and the first snapshots of the session to settle.
	time.Sleep(time.Second)

	for _, p := range players {
		p.mu.Lock()
		p.took = nil
		p.mu.Unlock()
	}

	end := time.Now().Add(time.Duration(seconds) * time.Second)

	var wg sync.WaitGroup

	for i, p := range players {
		wg.Go(func() {
			r := rand.New(rand.NewPCG(uint64(i), 0x1a7e))

			for time.Now().Before(end) {
				time.Sleep(time.Duration(r.Int64N(int64(between))))

				if p.room() {
					p.send(streams[i], f.orders.move(&arena.Move{X: r.Float64()*2 - 1, Y: r.Float64()*2 - 1}))
				}
			}
		})
	}

	wg.Wait()

	var took []time.Duration

	for i, p := range players {
		require.Eventually(t, func() bool { return p.unanswered() == 0 }, time.Minute, time.Millisecond,
			"player %d has commands with no reply", i)
		require.True(t, streams[i].open(), "player %d lost its session", i)

		p.mu.Lock()
		took = append(took, p.took...)
		p.mu.Unlock()
	}

	last := streams[0].tick()

	srv.stop()

	slices.Sort(took)
	require.NotEmpty(t, took)

	at := func(q float64) time.Duration { return took[min(int(q*float64(len(took))), len(took)-1)] }

	var sum time.Duration
	for _, d := range took {
		sum += d
	}

	t.Logf("%d Hz, %d s, %d commands from %d clients, the shard at tick %d; from a command being sent to its reply "+
		"being applied: mean %.2f ms, p10 %.2f ms, p50 %.2f ms, p90 %.2f ms, p99 %.2f ms, max %.2f ms",
		s.tickRate, seconds, len(took), clients, last,
		ms(sum/time.Duration(len(took))), ms(at(0.10)), ms(at(0.50)), ms(at(0.90)), ms(at(0.99)), ms(took[len(took)-1]))
}

// ms returns a duration in milliseconds.
func ms(d time.Duration) float64 { return float64(d) / float64(time.Millisecond) }
