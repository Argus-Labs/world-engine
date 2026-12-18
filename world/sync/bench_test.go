package sync_test

import (
	"fmt"
	"slices"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	worldv3 "github.com/argus-labs/world-engine/proto/gen/go/worldengine/world/v3"
	"github.com/argus-labs/world-engine/world"
	"github.com/argus-labs/world-engine/world/sync"
)

// BenchmarkBuild times Builder.Build, and nothing else, on the workload load describes: the timer
// is stopped while the tick is fed and run. ns/op and allocs/op are the mean over all ticks. The
// extra metrics are:
//
//   - p99-ns and max-ns: the slowest ticks;
//   - changed/tick: rows the tick inserted or updated, in every table, Private ones included;
//   - sent/tick: rows in one client's frame; events/tick and replies/tick likewise;
//   - B/tick: the bytes of one client's frame.
//
// Tier R is 2,000 entities and 16 clients, Tier S is 200 mobs and 4 clients.
func BenchmarkBuild(b *testing.B) {
	for _, tier := range tiers() {
		b.Run(tier.name, func(b *testing.B) { benchBuild(b, tier.mobs, tier.players) })
	}
}

type tier struct {
	name          string
	mobs, players int
}

func tiers() []tier {
	return []tier{{"TierR", 1984, 16}, {"TierS", 200, 4}}
}

// BenchmarkInterest measures a grid tick and its frames for 128 viewers.
// Each viewer sees a 128-row window and alternately gains and loses one
// more root. Rooms are interleaved in connection order.
func BenchmarkInterest(b *testing.B) {
	const viewers, width = 128, 128

	for _, rooms := range []int{1, 8, viewers} {
		b.Run(fmt.Sprintf("rooms=%d", rooms), func(b *testing.B) {
			l := newLoad(b, 2048, 0)
			tbl := l.shard.View().Table(0)
			roots := make([]world.Entity, tbl.Len())

			for i := range tbl.Len() {
				roots[i], _ = tbl.Row(i)
			}

			lists := make([]listInterest, rooms)

			stride := (len(roots) - width) / rooms

			for i := range lists {
				start := i * stride
				lists[i].show(roots[start : start+width]...)
			}

			for i := range viewers {
				id := world.PlayerIdentity(fmt.Sprintf("viewer%d", i))
				if _, err := l.builder.Connect(id, &lists[i%rooms]); err != nil {
					b.Fatal(err)
				}
			}

			tick := func() {
				for i := range lists {
					extra := roots[i*stride+width]
					if l.shard.TickNum()%2 == 0 {
						lists[i].set.Add(extra)
					} else {
						lists[i].set.Remove(extra)
					}
				}

				frames, err := l.builder.Build(l.step())
				if err != nil || len(frames) != viewers {
					b.Fatalf("%d frames, %v", len(frames), err)
				}
			}

			for range 4 {
				tick()
			}

			b.ReportAllocs()

			for b.Loop() {
				tick()
			}
		})
	}
}

// BenchmarkReconnect replaces one of 128 connections while the other
// sessions keep playing. It excludes encoding the new player's baseline.
func BenchmarkReconnect(b *testing.B) {
	for _, rows := range []int{128, 8192, 65536} {
		b.Run(fmt.Sprintf("rows=%d", rows), func(b *testing.B) {
			l := newLoad(b, rows, 128)
			i := 0

			b.ReportAllocs()

			for b.Loop() {
				if err := l.builder.Disconnect(l.ids[i]); err != nil {
					b.Fatal(err)
				}

				id, err := l.builder.Connect(l.inputs[i].Sender, nil)
				if err != nil {
					b.Fatal(err)
				}

				l.ids[i] = id
				i = (i + 1) % len(l.ids)
			}
		})
	}
}

// BenchmarkBaseline times the baseline of one session that joins the workload of BenchmarkBuild.
// B/baseline is its size, all parts together.
func BenchmarkBaseline(b *testing.B) {
	for _, tier := range tiers() {
		b.Run(tier.name, func(b *testing.B) {
			l := newLoad(b, tier.mobs, tier.players)

			for range 40 {
				if _, err := l.builder.Build(l.step()); err != nil {
					b.Fatal(err)
				}
			}

			size := 0

			b.ReportAllocs()

			for b.Loop() {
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

// BenchmarkMirror measures one client applying a baseline and the next
// second of updates. The server prepares the messages outside the timer.
func BenchmarkMirror(b *testing.B) {
	for _, tier := range tiers() {
		b.Run(tier.name, func(b *testing.B) {
			l := newLoad(b, tier.mobs, tier.players)

			messages, err := l.builder.Baseline(l.ids[0])
			if err != nil {
				b.Fatal(err)
			}

			for range 20 {
				frames, buildErr := l.builder.Build(l.step())
				if buildErr != nil {
					b.Fatal(buildErr)
				}

				messages = append(messages, frames[0].AppendTo(nil))
			}

			mirror := sync.NewMirror(l.catalog)

			b.ReportAllocs()

			for b.Loop() {
				for _, msg := range messages {
					if err := mirror.Apply(msg); err != nil {
						b.Fatal(err)
					}
				}
			}

			l.requireMirror(l.inputs[0].Sender, mirror)
		})
	}
}

func benchBuild(b *testing.B, mobs, players int) {
	b.Helper()

	l := newLoad(b, mobs, players)

	for range 40 {
		if _, err := l.builder.Build(l.step()); err != nil {
			b.Fatal(err)
		}
	}

	var (
		stats loadStats
		frame worldv3.ServerMessage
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

		stats.add(b, &result, frames[0].AppendTo(nil), &frame)

		b.StartTimer()
	}

	b.StopTimer()
	stats.report(b, took)
}

// loadStats is what the benchmark says about the ticks it timed, besides their mean.
type loadStats struct {
	changed, sent   int
	events, replies int
	bytes           int
}

func (s *loadStats) add(
	b *testing.B, result *world.TickResult, frame []byte, msg *worldv3.ServerMessage,
) {
	b.Helper()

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

	s.events += len(tick.GetEvents())
	s.replies += len(tick.GetReplies())
	s.bytes += len(frame)
}

func (s *loadStats) report(b *testing.B, took []time.Duration) {
	b.Helper()

	n := float64(b.N)

	slices.Sort(took)

	b.ReportMetric(float64(took[len(took)*99/100]), "p99-ns")
	b.ReportMetric(float64(took[len(took)-1]), "max-ns")
	b.ReportMetric(float64(s.changed)/n, "changed/tick")
	b.ReportMetric(float64(s.sent)/n, "sent/tick")
	b.ReportMetric(float64(s.events)/n, "events/tick")
	b.ReportMetric(float64(s.replies)/n, "replies/tick")
	b.ReportMetric(float64(s.bytes)/n, "B/tick")
}
