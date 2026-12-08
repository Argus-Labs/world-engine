package isc_test

import (
	"runtime"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/pkg/next/cardinal"
)

// BenchmarkIdleHooks is what a tick with no traffic pays for having a link: the three calls the
// host makes around it, on a link that is started and has nothing to do.
func BenchmarkIdleHooks(b *testing.B) {
	n := newNode(b, startBroker(b), "world.east", mail{}).start()

	var in []cardinal.Input

	res := cardinal.TickResult{Tick: n.shard.TickNum()}

	b.ReportAllocs()

	for b.Loop() {
		res.Tick++

		in = n.link.Admit(in[:0])
		n.link.Committed(&res, nil)
		n.link.Durable(res.Tick)
	}

	require.Empty(b, in)
}

// BenchmarkIdleTick is what a tick with no traffic pays inside the shard for the module: the same
// shard without it and with it.
func BenchmarkIdleTick(b *testing.B) {
	with := mail{}.modules()

	for _, c := range []struct {
		name    string
		modules []cardinal.ModuleDef
	}{{"without the module", with[:1]}, {"with the module", with}} {
		b.Run(c.name, func(b *testing.B) {
			shard, err := cardinal.NewShard(cardinal.ShardOptions{}, c.modules...)
			require.NoError(b, err)

			b.ReportAllocs()

			for b.Loop() {
				if _, err := shard.Tick(cardinal.TickInput{}); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

// meter measures the sections between begin and end: their allocations in some rounds, their
// time in the others. Reading the allocation counters stops the world and leaves the section's
// memory cold, so a section is counted or timed and never both.
//
// Go counts allocations for the whole process, and the process of a benchmark with traffic also
// holds the publishers, the reader, the NATS client and the broker. BenchmarkTenMessages therefore
// runs on one processor: a section does not block and is far shorter than the scheduler's time
// slice, so no other goroutine runs between its begin and its end, and what is counted is what
// the goroutine that drives the shard allocated.
type meter struct {
	stats    runtime.MemStats
	counting bool
	started  time.Time

	spent time.Duration
	timed int

	mallocs uint64
	bytes   uint64
	counted int
}

func (m *meter) begin(counting bool) {
	m.counting = counting

	if !counting {
		m.started = time.Now()

		return
	}

	runtime.ReadMemStats(&m.stats)

	// Unsigned arithmetic: what begin takes away, end puts back with the section's own on top.
	m.mallocs -= m.stats.Mallocs
	m.bytes -= m.stats.TotalAlloc
}

func (m *meter) end() {
	if !m.counting {
		m.spent += time.Since(m.started)
		m.timed++

		return
	}

	runtime.ReadMemStats(&m.stats)

	m.mallocs += m.stats.Mallocs
	m.bytes += m.stats.TotalAlloc
	m.counted++
}

// reading is what one section costs on average.
type reading struct {
	ns, allocs, bytes float64
	// whole says that every counted section allocated the same number of times: the count is
	// exact, and not an average over sections that differ.
	whole bool
}

func (m *meter) read() reading {
	return reading{
		ns:     float64(m.spent.Nanoseconds()) / float64(max(m.timed, 1)),
		allocs: float64(m.mallocs) / float64(max(m.counted, 1)),
		bytes:  float64(m.bytes) / float64(max(m.counted, 1)),
		whole:  m.counted > 0 && m.mallocs%uint64(m.counted) == 0,
	}
}

func (r reading) plus(o reading) reading {
	return reading{ns: r.ns + o.ns, allocs: r.allocs + o.allocs, bytes: r.bytes + o.bytes, whole: r.whole && o.whole}
}

// hookMeters measures the link's three calls, and the tick between them, for one shard.
type hookMeters struct {
	admit, committed, durable, tick meter
}

func (h *hookMeters) hooks() reading {
	return h.admit.read().plus(h.committed.read()).plus(h.durable.read())
}

// metered runs one tick of n as node.step does, with every part measured, and waits for the
// journal between the commit and the durability report.
func (h *hookMeters) metered(n *node, counting bool, host ...cardinal.Input) {
	n.inputs = append(n.inputs[:0], host...)

	h.admit.begin(counting)

	n.inputs = n.link.Admit(n.inputs)

	h.admit.end()

	h.tick.begin(counting)

	res, err := n.driver.Tick(cardinal.TickInput{Inputs: n.inputs})

	h.tick.end()

	if err != nil {
		n.t.Fatal(err)
	}

	h.committed.begin(counting)

	n.link.Committed(&res, res.Replies[len(host):])

	h.committed.end()

	n.sync()

	h.durable.begin(counting)

	n.link.Durable(n.driver.Durable())

	h.durable.end()
}

// BenchmarkTenMessages is what a tick pays for the link when ten messages cross it: on the shard
// that posts them, and on the shard that takes them.
//
// The two shards run in step. Each round the sender admits the ten acknowledgements of the round
// before and posts ten messages, its journal syncs, the link publishes; the receiver admits the
// ten, applies them, its journal syncs, the link acknowledges. Only the link's calls and the
// ticks are measured, on the goroutine that makes them (see meter). What the publishers, the
// reader and the broker do in between costs processor time elsewhere and never holds a tick up;
// BenchmarkThroughput says how fast that side goes.
//
// A third shard takes the same ten commands straight from the test, without a link: what the
// receiver's tick costs above that is the ten Arrived signals and the system that keeps the marks.
//
// The time per operation is not reported: it is mostly waiting for the broker on one processor.
func BenchmarkTenMessages(b *testing.B) {
	const perTick = 10

	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(1))

	broker := startBroker(b)

	east := newNode(b, broker, "world.east", mail{})
	west := newNode(b, broker, "world.west", mail{west: true})
	solo := newNode(b, broker, "world.solo", mail{west: true})

	for _, n := range []*node{east, west, solo} {
		// No snapshots: they are the journal's cost, and they would land on some ticks only.
		n.every = 1 << 40
		n.start()
	}

	var (
		sender, receiver hookMeters
		direct           meter
		total            uint64
		straight         = make([]cardinal.Input, perTick)
		bodies           = make([]East, perTick)
	)

	round := func(counting bool) {
		sender.metered(east, counting, east.send(west, perTick, total+1))

		total += perTick

		await(b, func() bool {
			return west.link.Stats().Queued == perTick && east.link.AcksWaiting() == perTick
		}, "the round's messages to be published and read")

		receiver.metered(west, counting)

		await(b, func() bool { return west.link.Stats().BrokerAcks == total },
			"the round's messages to be acknowledged")

		for i := range straight {
			n := total - perTick + uint64(i) + 1
			bodies[i] = East{N: n, Nonce: n}
			straight[i] = cardinal.Input{Sender: cardinal.ShardIdentity(string(east.addr)), Seq: n, Body: &bodies[i]}
		}

		direct.begin(counting)

		_, err := solo.driver.Tick(cardinal.TickInput{Inputs: straight})

		direct.end()

		if err != nil {
			b.Fatal(err)
		}
	}

	// The first rounds have no acknowledgements to admit and grow every buffer.
	for range 4 {
		round(false)
	}

	sender, receiver, direct = hookMeters{}, hookMeters{}, meter{}
	rounds := 0

	for b.Loop() {
		round(rounds%2 == 0)

		rounds++
	}

	requireCorrespondence(b, east, west)
	require.Equal(b, total, west.gotFrom(east).Count)
	require.Equal(b, total, solo.gotFrom(east).Count)
	require.Equal(b, perTick, east.outbox(), "the sender is not in a steady state")

	send, recv := sender.hooks(), receiver.hooks()

	b.ReportMetric(0, "ns/op")
	b.ReportMetric(send.ns, "send-ns/tick")
	b.ReportMetric(send.allocs, "send-allocs/tick")
	b.ReportMetric(send.bytes, "send-B/tick")
	b.ReportMetric(recv.ns, "recv-ns/tick")
	b.ReportMetric(recv.allocs, "recv-allocs/tick")
	b.ReportMetric(recv.bytes, "recv-B/tick")

	line := func(what string, r reading) {
		exact := "the same every tick"
		if !r.whole {
			exact = "an average"
		}

		b.Logf("%-32s %7.0f ns %6.2f allocs %7.1f B  (%s)", what, r.ns, r.allocs, r.bytes, exact)
	}

	// A benchmark shows ten lines of its log and no more.
	b.Logf("%d rounds of %d messages; per tick:", rounds, perTick)
	line("sender   Admit (10 acks)", sender.admit.read())
	line("sender   Committed (10 posts)", sender.committed.read())
	line("sender   Durable (10 released)", sender.durable.read())
	line("sender   the tick itself", sender.tick.read())
	line("receiver Admit (10 messages)", receiver.admit.read())
	line("receiver Committed (10 settled)", receiver.committed.read())
	line("receiver Durable (10 to ack)", receiver.durable.read())
	line("receiver the tick itself", receiver.tick.read())
	line("the same ten commands, no link", direct.read())
}

// BenchmarkThroughput is how fast one shard's messages reach another and are applied, end to
// end, through an embedded broker in the same process: the sender posts ten a tick as fast as it
// ticks, and the clock stops when the receiver has applied and acknowledged the last. One
// destination has one publisher, which sends one message at a time, so this is a rate per
// destination.
func BenchmarkThroughput(b *testing.B) {
	const perTick = 10

	broker := startBroker(b)
	js := broker.admin(b)

	east := newNode(b, broker, "world.east", mail{}).start()
	west := newNode(b, broker, "world.west", mail{west: true}).start()

	var total uint64

	begin := time.Now()

	for b.Loop() {
		east.step(east.send(west, perTick, total+1))
		west.step()

		total += perTick
	}

	pump(b, func() bool { return settled(b, js, east, west) }, "the backlog to drain", east, west)

	elapsed := time.Since(begin)

	requireCorrespondence(b, east, west)
	require.Equal(b, total, west.gotFrom(east).Count)

	b.ReportMetric(float64(total)/elapsed.Seconds(), "msgs/s")
	b.ReportMetric(0, "ns/op")
}
