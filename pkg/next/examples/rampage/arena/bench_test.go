package arena_test

import (
	"testing"

	"github.com/argus-labs/world-engine/pkg/next/examples/rampage/arena"
)

// BenchmarkArenaTick measures one tick of a full arena with its players fighting: the systems of
// the arena and of combat, and nothing of a host. The script that plays the players reads the
// shard's state to aim, which is not part of a tick and is not timed.
//
// The arena is filled and fought in for a while first, so that a tick of the measurement is a
// tick of the middle of a run: mobs at the heroes, effects on the mobs.
func BenchmarkArenaTick(b *testing.B) {
	for _, tier := range []struct {
		name string
		cfg  arena.Config
	}{
		{"TierS", arena.TierS()},
		{"TierR", arena.TierR()},
	} {
		b.Run(tier.name, func(b *testing.B) {
			w := newWorld(b, tier.cfg)
			play := script{seed: 17, players: tier.cfg.Seats}

			const warmUp = 400

			for tick := range warmUp {
				play.step(b, w, tick)
				w.Tick()
			}

			mobs := 0

			b.ReportAllocs()
			b.ResetTimer()

			for i := range b.N {
				b.StopTimer()
				play.step(b, w, warmUp+i)
				b.StartTimer()

				w.Tick()

				mobs += tableLen(b, w, "arena.Mob")
			}

			b.ReportMetric(float64(mobs)/float64(b.N), "mobs")
		})
	}
}
