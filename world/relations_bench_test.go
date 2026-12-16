package world_test

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/world"
)

// benchEffect is a row on an entity that belongs to another: a DoT on a monster.
type benchEffect struct {
	Target world.Entity
	Power  int64
}

// benchVictim marks the one entity each tick tears down.
type benchVictim struct{ Round uint64 }

type benchTally struct{ Power int64 }

// benchCleanup tears down last tick's victim with the effects on it, then sets up the next one
// with Children effects. With Scan set it finds the effects the way a system without relations
// has to: by reading the whole table. Otherwise it reads the victim's children and lets the
// destroy cascade.
type benchCleanup struct {
	Children int
	Scan     bool

	Victims world.Write[benchVictim]
	Effects world.Write[benchEffect]
	Tally   world.WriteSingleton[benchTally]
	World   world.Entities
}

func (s benchCleanup) Run(tick world.Tick) {
	tally := s.Tally.Mut()

	for victim := range s.Victims.All() {
		if s.Scan {
			for e, effect := range s.Effects.All() {
				if effect.Target == victim {
					tally.Power += effect.Power

					s.World.Destroy(e)
				}
			}
		} else {
			for _, effect := range s.Effects.Of(victim) {
				tally.Power += effect.Power
			}
		}

		s.World.Destroy(victim)
	}

	victim := s.World.Spawn("world")
	s.Victims.Set(victim, benchVictim{Round: uint64(tick.Number)})

	for range s.Children {
		if s.Scan {
			s.Effects.Set(s.World.Spawn("world"), benchEffect{Target: victim, Power: 1})
		} else {
			s.Effects.Set(s.World.SpawnChild(victim), benchEffect{Target: victim, Power: 1})
		}
	}
}

// BenchmarkSubtreeCleanup times one tick that tears down an entity with its child effects and
// builds the next one, in a shard whose effect table also holds the effects of bystanders: 1e3 or
// 1e5 of them. With relations the cost follows the number of children and does not move with the
// size of the table. The scan variant is the same work done by filtering the entire table.
//
// The op includes spawning the next victim and its children, and the commit that removes the rows
// and frees the slots, so it is an upper bound on the cleanup itself.
func BenchmarkSubtreeCleanup(b *testing.B) {
	run := func(b *testing.B, bystanders, children int, scan bool) {
		b.Helper()

		shard, err := world.New(world.Module("bench",
			world.Component[benchVictim](),
			world.Component[benchEffect](),
			world.Singleton[benchTally](),
			world.System(benchCleanup{Children: children, Scan: scan}),
		))
		require.NoError(b, err)

		for i := range bystanders / 2 {
			owner, spawnErr := shard.Spawn("world")
			require.NoError(b, spawnErr)

			for range 2 {
				_, spawnErr = shard.SpawnChild(owner, benchEffect{Target: owner, Power: int64(i)})
				require.NoError(b, spawnErr)
			}
		}

		// Let the buffers and the free list reach their steady size.
		for range 4 {
			_, err = shard.Tick()
			require.NoError(b, err)
		}

		b.ReportAllocs()

		for b.Loop() {
			if _, tickErr := shard.Tick(); tickErr != nil {
				b.Fatal(tickErr)
			}
		}

		b.StopTimer()

		tally, _ := world.GetSingleton[benchTally](shard)
		require.Equal(b, int64(children)*int64(shard.TickNum()-1), tally.Power, "every effect of every victim was read")
	}

	for _, bystanders := range []int{1_000, 100_000} {
		for _, children := range []int{0, 10, 100, 1_000} {
			b.Run(fmt.Sprintf("relations/table=%d/children=%d", bystanders, children), func(b *testing.B) {
				run(b, bystanders, children, false)
			})
		}

		b.Run(fmt.Sprintf("scan/table=%d/children=10", bystanders), func(b *testing.B) {
			run(b, bystanders, 10, true)
		})
	}
}

// benchOfSys reads the effects on Parents through Of, or by scanning the table.
type benchOfSys struct {
	Parents []world.Entity
	Scan    bool

	Effects world.Read[benchEffect]
	Tally   world.WriteSingleton[benchTally]
}

func (s benchOfSys) Run(world.Tick) {
	sum := int64(0)

	for _, parent := range s.Parents {
		if s.Scan {
			for _, effect := range s.Effects.All() {
				if effect.Target == parent {
					sum += effect.Power
				}
			}

			continue
		}

		for _, effect := range s.Effects.Of(parent) {
			sum += effect.Power
		}
	}

	s.Tally.Mut().Power = sum
}

// BenchmarkReadOf times reading the rows on one parent's children, through Of and by scanning,
// in tables of two sizes. The parent has eight children with a row each. ns/op is per parent.
func BenchmarkReadOf(b *testing.B) {
	const parentsPerTick = 64

	for _, rows := range []int{1_000, 100_000} {
		for _, scan := range []bool{false, true} {
			name := "of"
			if scan {
				name = "scan"
			}

			b.Run(fmt.Sprintf("%s/table=%d", name, rows), func(b *testing.B) {
				// The system is bound when the shard is built, so the parents it reads are spawned
				// first, in a shard of the same shape: entity IDs are the same in both.
				var parents []world.Entity

				build := func() *world.World {
					shard, err := world.New(world.Module("bench",
						world.Component[benchEffect](),
						world.Singleton[benchTally](),
						world.System(benchOfSys{Parents: parents, Scan: scan}),
					))
					require.NoError(b, err)

					var all []world.Entity

					for i := range rows / 8 {
						parent, spawnErr := shard.Spawn("world")
						require.NoError(b, spawnErr)

						all = append(all, parent)

						for range 8 {
							_, spawnErr = shard.SpawnChild(parent, benchEffect{Target: parent, Power: int64(i)})
							require.NoError(b, spawnErr)
						}
					}

					// Parents spread over the whole table.
					picked := make([]world.Entity, parentsPerTick)
					for i := range picked {
						picked[i] = all[(i*7919)%len(all)]
					}

					parents = picked

					return shard
				}

				build()

				shard := build()

				b.ReportAllocs()

				ticks := 0

				for b.Loop() {
					if _, err := shard.Tick(); err != nil {
						b.Fatal(err)
					}

					ticks++
				}

				b.ReportMetric(float64(b.Elapsed().Nanoseconds())/float64(ticks*parentsPerTick), "ns/parent")
			})
		}
	}
}
