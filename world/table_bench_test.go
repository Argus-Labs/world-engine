package world_test

import (
	"testing"

	"github.com/argus-labs/world-engine/world"
)

const benchEntities = 200

type benchHealth struct {
	HP    int32
	MaxHP int32
	Armor int32
	Flags uint32
}

type benchDirectSys struct {
	Targets []world.Entity
	Op      func(world.Write[benchHealth], []world.Entity)
	HP      world.Write[benchHealth]
}

func (s benchDirectSys) Run(world.Tick) {
	s.Op(s.HP, s.Targets)
}

func setupBenchShard(
	b *testing.B,
	op func(world.Write[benchHealth], []world.Entity),
) *world.World {
	b.Helper()

	entities := make([]world.Entity, benchEntities)
	mod := world.Module("bench",
		world.Component[benchHealth](world.Public),
		world.System(benchDirectSys{Targets: entities, Op: op}),
	)

	shard, err := world.New(mod)
	if err != nil {
		b.Fatal(err)
	}

	for i := range benchEntities {
		e, spawnErr := shard.Spawn("world", benchHealth{HP: 100, MaxHP: 100})
		if spawnErr != nil {
			b.Fatal(spawnErr)
		}

		entities[i] = e
	}

	return shard
}

// BenchmarkTableGet compares Read[T].Get across 200 entities against plain Go map and slice baselines.
func BenchmarkTableGet(b *testing.B) {
	b.Run("WorldReadGet_200", func(b *testing.B) {
		var sink int32

		shard := setupBenchShard(b, func(hp world.Write[benchHealth], targets []world.Entity) {
			var acc int32

			for _, e := range targets {
				if v, ok := hp.Get(e); ok {
					acc += v.HP
				}
			}

			sink = acc
		})

		b.ReportAllocs()
		b.ResetTimer()

		for range b.N {
			if _, err := shard.Tick(); err != nil {
				b.Fatal(err)
			}
		}

		_ = sink
	})

	b.Run("PlainGoMapGet_200", func(b *testing.B) {
		m := make(map[world.Entity]benchHealth, benchEntities)
		targets := make([]world.Entity, benchEntities)

		for i := range benchEntities {
			e := world.Entity(uint64(i)<<32 | 1)
			targets[i] = e
			m[e] = benchHealth{HP: 100, MaxHP: 100}
		}

		var sink int32

		b.ReportAllocs()
		b.ResetTimer()

		for range b.N {
			var acc int32

			for _, e := range targets {
				if v, ok := m[e]; ok {
					acc += v.HP
				}
			}

			sink = acc
		}

		_ = sink
	})

	b.Run("PlainGoSliceIndex_200", func(b *testing.B) {
		s := make([]benchHealth, benchEntities)
		for i := range s {
			s[i] = benchHealth{HP: 100, MaxHP: 100}
		}

		var sink int32

		b.ReportAllocs()
		b.ResetTimer()

		for range b.N {
			var acc int32

			for i := range benchEntities {
				acc += s[i].HP
			}

			sink = acc
		}

		_ = sink
	})
}

// BenchmarkTableMut compares Write[T].Mut (including dirty tracking + undo log) across 200 entities
// against plain Go map-of-pointers and slice baselines.
func BenchmarkTableMut(b *testing.B) {
	b.Run("WorldWriteMut_200", func(b *testing.B) {
		shard := setupBenchShard(b, func(hp world.Write[benchHealth], targets []world.Entity) {
			for _, e := range targets {
				if p := hp.Mut(e); p != nil {
					p.HP--
				}
			}
		})

		b.ReportAllocs()
		b.ResetTimer()

		for range b.N {
			if _, err := shard.Tick(); err != nil {
				b.Fatal(err)
			}
		}
	})

	b.Run("PlainGoMapPtrMut_200", func(b *testing.B) {
		m := make(map[world.Entity]*benchHealth, benchEntities)
		targets := make([]world.Entity, benchEntities)

		for i := range benchEntities {
			e := world.Entity(uint64(i)<<32 | 1)
			targets[i] = e
			m[e] = &benchHealth{HP: 100, MaxHP: 100}
		}

		b.ReportAllocs()
		b.ResetTimer()

		for range b.N {
			for _, e := range targets {
				if p := m[e]; p != nil {
					p.HP--
				}
			}
		}
	})

	b.Run("PlainGoSliceMut_200", func(b *testing.B) {
		s := make([]benchHealth, benchEntities)
		for i := range s {
			s[i] = benchHealth{HP: 100, MaxHP: 100}
		}

		b.ReportAllocs()
		b.ResetTimer()

		for range b.N {
			for i := range s {
				s[i].HP--
			}
		}
	})
}

// benchPos is a component of floats. Every NaN is one value, so its rows are compared and hashed
// float by float and not as a run of bytes: the cost BenchmarkTableMut's integer component does
// not show.
type benchPos struct{ X, Y float32 }

type benchMoveSys struct {
	Targets []world.Entity
	Pos     world.Write[benchPos]
}

func (s benchMoveSys) Run(tick world.Tick) {
	x := float32(tick.Number % 1024)

	for _, e := range s.Targets {
		if p := s.Pos.Mut(e); p != nil {
			p.Y = p.X
			p.X = x
		}
	}
}

// BenchmarkTableMutFloats is BenchmarkTableMut's World case on a component that holds floats:
// 200 rows changed through Mut every tick, with the commit that compares and hashes them.
func BenchmarkTableMutFloats(b *testing.B) {
	entities := make([]world.Entity, benchEntities)

	shard, err := world.New(world.Module("bench",
		world.Component[benchPos](world.Public),
		world.System(benchMoveSys{Targets: entities}),
	))
	if err != nil {
		b.Fatal(err)
	}

	for i := range entities {
		entities[i], err = shard.Spawn("world", benchPos{X: float32(i)})
		if err != nil {
			b.Fatal(err)
		}
	}

	b.ReportAllocs()
	b.ResetTimer()

	for range b.N {
		if _, tickErr := shard.Tick(); tickErr != nil {
			b.Fatal(tickErr)
		}
	}
}

// BenchmarkTableSet compares Write[T].Set (in-place update) across 200 entities against plain Go map and slice.
func BenchmarkTableSet(b *testing.B) {
	b.Run("WorldWriteSet_200", func(b *testing.B) {
		shard := setupBenchShard(b, func(hp world.Write[benchHealth], targets []world.Entity) {
			for _, e := range targets {
				hp.Set(e, benchHealth{HP: 99, MaxHP: 100})
			}
		})

		b.ReportAllocs()
		b.ResetTimer()

		for range b.N {
			if _, err := shard.Tick(); err != nil {
				b.Fatal(err)
			}
		}
	})

	b.Run("PlainGoMapSet_200", func(b *testing.B) {
		m := make(map[world.Entity]benchHealth, benchEntities)
		targets := make([]world.Entity, benchEntities)

		for i := range benchEntities {
			e := world.Entity(uint64(i)<<32 | 1)
			targets[i] = e
			m[e] = benchHealth{HP: 100, MaxHP: 100}
		}

		b.ReportAllocs()
		b.ResetTimer()

		for range b.N {
			for _, e := range targets {
				m[e] = benchHealth{HP: 99, MaxHP: 100}
			}
		}
	})

	b.Run("PlainGoSliceSet_200", func(b *testing.B) {
		s := make([]benchHealth, benchEntities)
		for i := range s {
			s[i] = benchHealth{HP: 100, MaxHP: 100}
		}

		b.ReportAllocs()
		b.ResetTimer()

		for range b.N {
			for i := range s {
				s[i] = benchHealth{HP: 99, MaxHP: 100}
			}
		}
	})
}

// BenchmarkTableAll compares Read[T].All() iteration across 200 entities against plain Go map and slice.
func BenchmarkTableAll(b *testing.B) {
	b.Run("WorldAll_200", func(b *testing.B) {
		var sink int32

		shard := setupBenchShard(b, func(hp world.Write[benchHealth], _ []world.Entity) {
			var acc int32

			for _, v := range hp.All() {
				acc += v.HP
			}

			sink = acc
		})

		b.ReportAllocs()
		b.ResetTimer()

		for range b.N {
			if _, err := shard.Tick(); err != nil {
				b.Fatal(err)
			}
		}

		_ = sink
	})

	b.Run("PlainGoMapRange_200", func(b *testing.B) {
		m := make(map[world.Entity]benchHealth, benchEntities)
		for i := range benchEntities {
			m[world.Entity(uint64(i)<<32|1)] = benchHealth{HP: 100, MaxHP: 100}
		}

		var sink int32

		b.ReportAllocs()
		b.ResetTimer()

		for range b.N {
			var acc int32

			for _, v := range m {
				acc += v.HP
			}

			sink = acc
		}

		_ = sink
	})

	b.Run("PlainGoSliceRange_200", func(b *testing.B) {
		s := make([]benchHealth, benchEntities)
		for i := range s {
			s[i] = benchHealth{HP: 100, MaxHP: 100}
		}

		var sink int32

		b.ReportAllocs()
		b.ResetTimer()

		for range b.N {
			var acc int32

			for i := range s {
				acc += s[i].HP
			}

			sink = acc
		}

		_ = sink
	})
}
