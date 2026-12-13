package journal_test

import (
	"context"
	"math"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/internal/testgame/combat"
	"github.com/argus-labs/world-engine/pkg/world"
	"github.com/argus-labs/world-engine/pkg/world/journal"
	"github.com/argus-labs/world-engine/pkg/world/wire"
)

// tier is the size of a combat world.
type tier struct{ players, mobs int }

func tierS() tier { return tier{4, 200} }
func tierR() tier { return tier{16, 1984} }

type combatWorld struct {
	tier    tier
	shard   *world.World
	catalog *wire.Catalog
	lock    string
}

func newCombatWorld(tb testing.TB, size tier) *combatWorld {
	tb.Helper()

	shard, err := world.NewWithOptions(world.Options{}, combat.Module())
	require.NoError(tb, err)
	catalog, err := wire.BindText(shard.Schema(), combat.WireLock(), combat.WireCodecs()...)
	require.NoError(tb, err)

	for i := range size.players {
		name, owner := arenaPlayer(i)
		_, err = shard.Spawn(owner, combat.PlayerTag{Nickname: name}, combat.Health{HP: 1000000, MaxHP: 1000000})
		require.NoError(tb, err)
	}

	for i := range size.mobs {
		_, err = shard.Spawn(world.HostIdentity, combat.Position{X: float64(i)}, combat.Velocity{Y: 1})
		require.NoError(tb, err)
	}

	return &combatWorld{tier: size, shard: shard, catalog: catalog, lock: combat.WireLock()}
}

func (w *combatWorld) script() [][]world.Input {
	inputs := make([][]world.Input, w.tier.mobs)
	for tick := range inputs {
		for i := range w.tier.players {
			name, owner := arenaPlayer(i)
			inputs[tick] = append(
				inputs[tick],
				world.Input{Sender: owner, Body: combat.AttackPlayerCommand{TargetNickname: name, Damage: 1}},
			)
		}
	}

	return inputs
}

func (w *combatWorld) options() journal.Options {
	// No snapshot tick falls inside a benchmark: the log's cost is measured alone.
	return journal.Options{Catalog: w.catalog, Lock: w.lock, SnapshotEvery: math.MaxUint64, KeepSnapshots: -1}
}

func (w *combatWorld) start(
	tb testing.TB, storage journal.Storage, opts journal.Options,
) (*journal.Journal, *journal.Driver) {
	tb.Helper()

	j, err := journal.Open(storage, opts)
	require.NoError(tb, err)

	_, err = j.Recover(w.shard)
	require.NoError(tb, err)

	driver, err := journal.NewDriver(j, w.shard)
	require.NoError(tb, err)

	return j, driver
}

// sink is a storage that keeps nothing and counts what it was given. It takes the storage's cost
// out of a measurement, and keeps a long benchmark from holding its whole log in memory.
type sink struct {
	*journal.MemStorage

	logBytes      atomic.Int64
	snapshots     atomic.Int64
	snapshotBytes atomic.Int64
}

func newSink() *sink {
	return &sink{MemStorage: journal.NewMemStorage()}
}

func (s *sink) AppendSegment(_ context.Context, _ uint64, data []byte) error {
	s.logBytes.Add(int64(len(data)))

	return nil
}

func (s *sink) SyncSegment(context.Context, uint64) error {
	return nil
}

func (s *sink) WriteSnapshot(_ context.Context, _ uint64, data []byte) error {
	s.snapshots.Add(1)
	s.snapshotBytes.Add(int64(len(data)))

	return nil
}

// journaledTick is one way of running the tier S tick with a journal.
type journaledTick struct {
	// file writes to a file storage, and otherwise to one that discards.
	file   bool
	policy journal.SyncPolicy
	// paced makes the loop rest after every tick, as a loop that ticks twenty times a second does:
	// every tick is then a batch of its own, with its own wake of the writer and its own sync.
	paced bool
}

// pacedRest is how long a paced loop rests between ticks: longer than a sync to a disk takes, and
// short enough for a benchmark to get through a few hundred ticks.
const pacedRest = 5 * time.Millisecond

func (c journaledTick) run(b *testing.B) {
	b.Helper()

	var storage journal.Storage = newSink()

	if c.file {
		file, err := journal.NewFileStorage(b.TempDir())
		require.NoError(b, err)

		storage = file
	}

	cw := newCombatWorld(b, tierS())
	inputs := cw.script()

	opts := cw.options()
	opts.Sync = c.policy

	j, driver := cw.start(b, storage, opts)
	ctx := testContext(b)

	var inAppend, inTick time.Duration

	b.ReportAllocs()
	b.ResetTimer()

	for tick := range b.N {
		in := inputs[tick%len(inputs)]

		if !c.paced {
			if _, err := driver.Tick(world.TickInput{Inputs: in}); err != nil {
				b.Fatal(err)
			}

			continue
		}

		// A paced tick is taken apart, so that the journal's share of it is timed on its own and
		// not found by subtracting one slow tick from another. For a tick that does not abort and
		// is not a snapshot tick, Driver.Tick is this append and this tick.
		shard := cw.shard
		start := time.Now()

		err := j.Append(journal.TickRecord{Tick: shard.TickNum() + 1, PrevDigest: shard.Digest(), Inputs: in})
		if err != nil {
			b.Fatal(err)
		}

		appended := time.Now()

		if _, err := shard.Tick(world.TickInput{Inputs: in}); err != nil {
			b.Fatal(err)
		}

		inAppend += appended.Sub(start)
		inTick += time.Since(appended)

		time.Sleep(pacedRest)
	}

	// The writer's work on the last ticks is the benchmark's too: without the wait, how much of it
	// fell inside the measurement would be a matter of timing.
	if err := j.Sync(ctx); err != nil {
		b.Fatal(err)
	}

	b.StopTimer()

	stats := j.Stats()
	require.NoError(b, j.Close(ctx))

	b.ReportMetric(float64(stats.Bytes)/float64(stats.Records), "B/record")
	b.ReportMetric(float64(stats.Records)/float64(max(stats.Batches, 1)), "records/batch")

	if c.paced {
		b.ReportMetric(float64(inAppend.Nanoseconds())/float64(b.N), "append-ns/op")
		b.ReportMetric(float64(inTick.Nanoseconds())/float64(b.N), "tick-ns/op")
	}
}

// BenchmarkTierSCombatTick measures four player commands per tick on a shard with 200 extra
// position rows. Compare Bare with the journal cases to measure the cost of logging.
//
// The journal's work is in two places: the tick loop encodes the record and hands it over, and the
// writer's goroutine writes it and syncs it. Every case waits for the writer before the clock
// stops, so ns/op and allocs/op count both. With -cpu 1 the two share a processor and the
// difference from Bare is the journal's whole cost; with more, the writer's part runs beside the
// loop and the difference is what the loop is slowed by.
//
//   - JournalSink writes to a storage that discards, so the journal's own work is measured.
//   - JournalFile writes to a file and syncs every batch, which is the default policy.
//   - JournalFileNoSync writes to a file and leaves syncing to the operating system.
//
// The paced cases rest between ticks to give the writer time to finish each batch.
// Compare records/batch and append-ns/op across the paced and unpaced cases.
func BenchmarkTierSCombatTick(b *testing.B) {
	b.Run("Bare", func(b *testing.B) {
		cw := newCombatWorld(b, tierS())
		inputs := cw.script()

		b.ReportAllocs()
		b.ResetTimer()

		for tick := range b.N {
			if _, err := cw.shard.Tick(world.TickInput{Inputs: inputs[tick%len(inputs)]}); err != nil {
				b.Fatal(err)
			}
		}
	})

	b.Run("BarePaced", func(b *testing.B) {
		cw := newCombatWorld(b, tierS())
		inputs := cw.script()

		var inTick time.Duration

		b.ReportAllocs()
		b.ResetTimer()

		for tick := range b.N {
			start := time.Now()

			if _, err := cw.shard.Tick(world.TickInput{Inputs: inputs[tick%len(inputs)]}); err != nil {
				b.Fatal(err)
			}

			inTick += time.Since(start)

			time.Sleep(pacedRest)
		}

		b.ReportMetric(float64(inTick.Nanoseconds())/float64(b.N), "tick-ns/op")
	})

	for _, c := range []struct {
		name string
		tick journaledTick
	}{
		{"JournalSink", journaledTick{}},
		{"JournalFile", journaledTick{file: true}},
		{"JournalFileNoSync", journaledTick{file: true, policy: journal.SyncNone}},
		{"JournalSinkPaced", journaledTick{paced: true}},
		{"JournalFilePaced", journaledTick{file: true, paced: true}},
	} {
		b.Run(c.name, c.tick.run)
	}
}

// BenchmarkTierRSnapshot measures the cost of a snapshot of 2,000 entities.
//
//   - Encode is wire.AppendState of the shard's state into a buffer that is reused.
//   - Take is everything the tick loop does at a snapshot tick: the envelope, the same encoding,
//     and handing the buffer to the writer, which checksums it and gives it to a storage that
//     discards it.
//
// B/snapshot is the size of the stored snapshot, envelope and lock text included.
func BenchmarkTierRSnapshot(b *testing.B) {
	b.Run("Encode", func(b *testing.B) {
		cw := newCombatWorld(b, tierR())
		view := cw.shard.View()

		require.Equal(b, 2000, view.EntitySlots()-len(view.FreeList()), "live entities")

		encoded, err := wire.EncodeState(cw.catalog, view)
		require.NoError(b, err)

		buf := make([]byte, 0, len(encoded)+64)

		b.ReportAllocs()
		b.SetBytes(int64(len(encoded)))
		b.ResetTimer()

		for range b.N {
			if buf, err = wire.AppendState(buf[:0], cw.catalog, view); err != nil {
				b.Fatal(err)
			}
		}

		b.ReportMetric(float64(len(encoded)), "B/state")
	})

	b.Run("Take", func(b *testing.B) {
		cw := newCombatWorld(b, tierR())
		storage := newSink()
		j, driver := cw.start(b, storage, cw.options())

		// The first snapshots size the buffers the journal then reuses.
		for range 4 {
			require.NoError(b, driver.TakeSnapshot())
			require.NoError(b, j.Sync(testContext(b)))
		}

		before, beforeBytes := storage.snapshots.Load(), storage.snapshotBytes.Load()

		b.ReportAllocs()
		b.ResetTimer()

		for range b.N {
			if err := driver.TakeSnapshot(); err != nil {
				b.Fatal(err)
			}
		}

		b.StopTimer()
		require.NoError(b, j.Close(testContext(b)))

		written := storage.snapshots.Load() - before
		require.Positive(b, written)

		size := (storage.snapshotBytes.Load() - beforeBytes) / written

		b.SetBytes(size)
		b.ReportMetric(float64(size), "B/snapshot")
	})
}
