package replica_test

import (
	"slices"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/argus-labs/world-engine/pkg/next/cardinal"
	cardinalv2 "github.com/argus-labs/world-engine/proto/gen/go/worldengine/cardinal/v2"
)

// BenchmarkBuild times Builder.Build, and nothing else, on the workload load describes: the timer
// is stopped while the tick is fed and run. ns/op and allocs/op are the mean over all ticks. The
// extra metrics are:
//
//   - flush-ns and quiet-ns: the mean of the ticks whose number 4 divides, on which a SyncEvery(4)
//     table is flushed, and of the others. The two differ only in the Matched variant;
//   - p99-ns and max-ns: the slowest ticks;
//   - changed/tick: rows the tick inserted or updated, in every table, Private ones included;
//   - sent/tick: rows in one client's frame; events/tick and replies/tick likewise;
//   - B/tick: the bytes of one client's frame.
//
// Run it with a number of ticks 20 divides, so that every kind of tick has its share:
//
//	taskset -c 0-5 go test -run '^$' -bench BenchmarkBuild -benchtime 4000x -count 5 ./pkg/next/cardinal/replica
//
// Tier R is 2,000 entities and 16 clients, Tier S is 200 mobs and 4 clients. 20Hz sends every
// table every tick; Matched is M0 experiment 2's matched rates.
func BenchmarkBuild(b *testing.B) {
	for _, tier := range tiers() {
		b.Run(tier.name+"/20Hz", func(b *testing.B) { benchBuild(b, tier.mobs, tier.players, false) })
		b.Run(tier.name+"/Matched", func(b *testing.B) { benchBuild(b, tier.mobs, tier.players, true) })
	}
}

type tier struct {
	name          string
	mobs, players int
}

func tiers() []tier {
	return []tier{{"TierR", 1984, 16}, {"TierS", 200, 4}}
}

// BenchmarkBaseline times the baseline of one session that joins the workload of BenchmarkBuild at
// the matched rates, where a baseline is written from the values last sent. B/baseline is its
// size, all parts together.
func BenchmarkBaseline(b *testing.B) {
	for _, tier := range tiers() {
		b.Run(tier.name, func(b *testing.B) {
			l := newLoad(b, tier.mobs, tier.players, true)

			for range 40 {
				if _, err := l.builder.Build(l.step()); err != nil {
					b.Fatal(err)
				}
			}

			size := 0

			b.ReportAllocs()
			b.ResetTimer()

			for range b.N {
				parts, err := l.builder.Baseline(l.ids[0])
				if err != nil {
					b.Fatal(err)
				}

				size = 0
				for _, part := range parts {
					size += len(part)
				}
			}

			b.ReportMetric(float64(size), "B/baseline")
		})
	}
}

func benchBuild(b *testing.B, mobs, players int, matched bool) {
	b.Helper()

	l := newLoad(b, mobs, players, matched)

	// Past the growth of every buffer, and through two whole cycles of the slowest table.
	for range 40 {
		if _, err := l.builder.Build(l.step()); err != nil {
			b.Fatal(err)
		}
	}

	var (
		stats loadStats
		frame cardinalv2.ServerMessage
		took  = make([]time.Duration, 0, b.N)
	)

	b.ReportAllocs()
	b.ResetTimer()

	for range b.N {
		b.StopTimer()

		result := l.step()

		b.StartTimer()

		start := time.Now()
		frames, err := l.builder.Build(result)
		elapsed := time.Since(start)

		b.StopTimer()

		if err != nil || len(frames) != players {
			b.Fatalf("%d frames, %v", len(frames), err)
		}

		took = append(took, elapsed)
		stats.add(b, &result, elapsed, frames[0].AppendTo(nil), &frame)

		b.StartTimer()
	}

	b.StopTimer()
	stats.report(b, took)
}

// loadStats is what the benchmark says about the ticks it timed, besides their mean.
type loadStats struct {
	flush, quiet    time.Duration
	flushes, quiets int
	changed, sent   int
	events, replies int
	bytes           int
}

func (s *loadStats) add(
	b *testing.B, result *cardinal.TickResult, took time.Duration, frame []byte, msg *cardinalv2.ServerMessage,
) {
	b.Helper()

	if result.Tick%4 == 0 {
		s.flush += took
		s.flushes++
	} else {
		s.quiet += took
		s.quiets++
	}

	for i := range result.Changes.Tables {
		s.changed += len(result.Changes.Tables[i].Inserted) + len(result.Changes.Tables[i].Updated)
	}

	if err := proto.Unmarshal(frame, msg); err != nil {
		b.Fatal(err)
	}

	tick := msg.GetTick()
	for _, table := range tick.GetUpserts() {
		s.sent += len(table.GetRows())
	}

	for _, batch := range tick.GetEvents() {
		s.events += len(batch.GetPayloads())
	}

	s.replies += len(tick.GetReplies())
	s.bytes += len(frame)
}

func (s *loadStats) report(b *testing.B, took []time.Duration) {
	b.Helper()

	n := float64(b.N)

	slices.Sort(took)

	if s.flushes > 0 {
		b.ReportMetric(float64(s.flush)/float64(s.flushes), "flush-ns")
	}

	if s.quiets > 0 {
		b.ReportMetric(float64(s.quiet)/float64(s.quiets), "quiet-ns")
	}

	b.ReportMetric(float64(took[len(took)*99/100]), "p99-ns")
	b.ReportMetric(float64(took[len(took)-1]), "max-ns")
	b.ReportMetric(float64(s.changed)/n, "changed/tick")
	b.ReportMetric(float64(s.sent)/n, "sent/tick")
	b.ReportMetric(float64(s.events)/n, "events/tick")
	b.ReportMetric(float64(s.replies)/n, "replies/tick")
	b.ReportMetric(float64(s.bytes)/n, "B/tick")
}
