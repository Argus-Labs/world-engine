package journal_test

import (
	"context"
	"math"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/internal/testgame/combat"
	"github.com/argus-labs/world-engine/pkg/next/cardinal"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/journal"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/wire"
)

// tier is the size of a combat world.
type tier struct{ players, mobs int }

func tierS() tier { return tier{4, 200} }
func tierR() tier { return tier{16, 1984} }

type combatWorld struct {
	tier    tier
	shard   *cardinal.Shard
	catalog *wire.Catalog
	lock    string
}

func newCombatWorld(tb testing.TB, size tier) *combatWorld {
	tb.Helper()

	shard, err := cardinal.NewShard(cardinal.ShardOptions{}, combat.Module())
	require.NoError(tb, err)
	catalog, err := wire.BindText(shard.Schema(), combat.WireLock(), combat.WireCodecs()...)
	require.NoError(tb, err)

	for i := range size.players {
		name, owner := arenaPlayer(i)
		_, err = shard.Spawn(owner, combat.PlayerTag{Nickname: name}, combat.Health{HP: 1000000, MaxHP: 1000000})
		require.NoError(tb, err)
	}

	for i := range size.mobs {
		_, err = shard.Spawn(cardinal.HostIdentity, combat.Position{X: float64(i)}, combat.Velocity{Y: 1})
		require.NoError(tb, err)
	}

	return &combatWorld{tier: size, shard: shard, catalog: catalog, lock: combat.WireLock()}
}

func (w *combatWorld) script() [][]cardinal.Input {
	inputs := make([][]cardinal.Input, w.tier.mobs)
	for tick := range inputs {
		for i := range w.tier.players {
			name, owner := arenaPlayer(i)
			inputs[tick] = append(
				inputs[tick],
				cardinal.Input{Sender: owner, Body: combat.AttackPlayerCommand{TargetNickname: name, Damage: 1}},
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
	tb testing.TB, storage journal.Storage, opts journal.Options, setup ...func(*journal.Journal),
) (*journal.Journal, *journal.Driver) {
	tb.Helper()

	j, err := journal.Open(storage, opts)
	require.NoError(tb, err)

	for _, f := range setup {
		f(j)
	}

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
	// unverified turns off the writer's check that each record decodes again.
	unverified bool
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

	world := newCombatWorld(b, tierS())
	inputs := world.script()

	opts := world.options()
	opts.Sync = c.policy

	var setup []func(*journal.Journal)
	if c.unverified {
		setup = append(setup, (*journal.Journal).TrustInputs)
	}

	j, driver := world.start(b, storage, opts, setup...)
	ctx := testContext(b)

	var inAppend, inTick time.Duration

	b.ReportAllocs()
	b.ResetTimer()

	for tick := range b.N {
		in := inputs[tick%len(inputs)]

		if !c.paced {
			if _, err := driver.Tick(cardinal.TickInput{Inputs: in}); err != nil {
				b.Fatal(err)
			}

			continue
		}

		// A paced tick is taken apart, so that the journal's share of it is timed on its own and
		// not found by subtracting one slow tick from another. For a tick that does not abort and
		// is not a snapshot tick, Driver.Tick is this append and this tick.
		shard := world.shard
		start := time.Now()

		err := j.Append(journal.TickRecord{Tick: shard.TickNum() + 1, PrevDigest: shard.Digest(), Inputs: in})
		if err != nil {
			b.Fatal(err)
		}

		appended := time.Now()

		if _, err := shard.Tick(cardinal.TickInput{Inputs: in}); err != nil {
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

// BenchmarkTierSCombatTick is criterion 4's first half: the tier S combat tick without a journal
// and with one. The difference between Bare and a Journal case is what the log costs a tick.
//
// The journal's work is in two places: the tick loop encodes the record and hands it over, and the
// writer's goroutine checks it, writes it and syncs it. Every case waits for the writer before the
// clock stops, so ns/op and allocs/op count both. With -cpu 1 the two share a processor and the
// difference from Bare is the journal's whole cost; with more, the writer's part runs beside the
// loop and the difference is what the loop is slowed by.
//
//   - JournalSink writes to a storage that discards, so the journal's own work is measured.
//   - JournalSinkUnverified does the same without the writer's check that each record decodes
//     again. The check is there only because the wire package exports no decoder that accepts every
//     string the encoder writes; this is what the journal costs once it does.
//   - JournalFile writes to a file and syncs every batch, which is the default policy.
//   - JournalFileNoSync writes to a file and leaves syncing to the operating system.
//
// The tick loop's side of the journal allocates nothing (TestAppendAllocatesNothing). The writer's
// goroutine allocates in two places, and allocs/op counts both. The check allocates for every
// record: 69 times for this tick's fourteen inputs. And each call to the storage has a deadline,
// which is a context of four allocations: eight for a batch that is written and synced, however
// many records are in it. So allocs/op is Bare's eight, the check's 69, and eight divided by
// records/batch.
//
// A loop that never rests hands the writer hundreds of ticks at a time, and one sync covers them
// all. A shard at twenty ticks a second hands it one. The Paced cases do that: the loop rests after
// every tick, the writer is woken for every tick, and with a file every tick has a sync of its
// own. Their ns/op is mostly the rest. append-ns/op is the time the tick loop spends handing the
// record to the journal, which is all the journal costs the loop, and tick-ns/op the time in the
// tick itself. Both are several times what they are in a loop that never rests, journal or no
// journal, because the processor has gone on to other things in between: compare BarePaced's
// tick-ns/op with Bare's ns/op. Run the Paced cases with -cpu 1 and with more: with one processor
// JournalFilePaced's tick-ns/op has measured well above BarePaced's, and with six it has not.
//
// B/record is the size of one tick's record in the log.
func BenchmarkTierSCombatTick(b *testing.B) {
	b.Run("Bare", func(b *testing.B) {
		world := newCombatWorld(b, tierS())
		inputs := world.script()

		b.ReportAllocs()
		b.ResetTimer()

		for tick := range b.N {
			if _, err := world.shard.Tick(cardinal.TickInput{Inputs: inputs[tick%len(inputs)]}); err != nil {
				b.Fatal(err)
			}
		}
	})

	b.Run("BarePaced", func(b *testing.B) {
		world := newCombatWorld(b, tierS())
		inputs := world.script()

		var inTick time.Duration

		b.ReportAllocs()
		b.ResetTimer()

		for tick := range b.N {
			start := time.Now()

			if _, err := world.shard.Tick(cardinal.TickInput{Inputs: inputs[tick%len(inputs)]}); err != nil {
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
		{"JournalSinkUnverified", journaledTick{unverified: true}},
		{"JournalFile", journaledTick{file: true}},
		{"JournalFileNoSync", journaledTick{file: true, policy: journal.SyncNone}},
		{"JournalSinkPaced", journaledTick{paced: true}},
		{"JournalFilePaced", journaledTick{file: true, paced: true}},
	} {
		b.Run(c.name, c.tick.run)
	}
}

// BenchmarkTierRSnapshot is criterion 4's second half: what a snapshot of 2,000 entities costs.
//
//   - Encode is wire.AppendState of the shard's state into a buffer that is reused.
//   - Take is everything the tick loop does at a snapshot tick: the envelope, the same encoding,
//     and handing the buffer to the writer, which checksums it and gives it to a storage that
//     discards it.
//
// B/snapshot is the size of the stored snapshot, envelope and lock text included.
func BenchmarkTierRSnapshot(b *testing.B) {
	b.Run("Encode", func(b *testing.B) {
		world := newCombatWorld(b, tierR())
		view := world.shard.View()

		require.Equal(b, 2000, view.EntitySlots()-len(view.FreeList()), "live entities")

		encoded, err := wire.EncodeState(world.catalog, view)
		require.NoError(b, err)

		buf := make([]byte, 0, len(encoded)+64)

		b.ReportAllocs()
		b.SetBytes(int64(len(encoded)))
		b.ResetTimer()

		for range b.N {
			if buf, err = wire.AppendState(buf[:0], world.catalog, view); err != nil {
				b.Fatal(err)
			}
		}

		b.ReportMetric(float64(len(encoded)), "B/state")
	})

	b.Run("Take", func(b *testing.B) {
		world := newCombatWorld(b, tierR())
		storage := newSink()
		j, driver := world.start(b, storage, world.options())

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
