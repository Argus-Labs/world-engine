package journal_test

import (
	"context"
	"fmt"
	"math"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/pkg/next/cardinal"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/journal"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/wire"
	"github.com/argus-labs/world-engine/pkg/next/examples/rampage/combat"
)

// tier is the size of a combat world.
type tier struct {
	players int
	mobs    int
	// statused mobs carry a DoT and a buff, as children. marked mobs are stunned, marked and
	// stacked.
	statused int
	marked   int
	contacts int
	// hits is the number of ability hits that land each tick.
	hits int
}

// tierS is the world of BenchmarkRampageCombatTick200Mobs in the combat example, whose builders
// this file copies because they live in that package's tests: 4 players with 4 abilities each, 200
// mobs and a boss, 40 DoTs, 40 buffs, 10 contacts, and 10 ability hits and 4 commands per tick.
func tierS() tier {
	return tier{players: 4, mobs: 200, statused: 40, marked: 20, contacts: 10, hits: 10}
}

// tierR is 2,000 entities and 16 clients, with rows like tier S's: 16 players, 64 abilities, a
// boss, 1,399 mobs, 260 DoTs and 260 buffs.
func tierR() tier {
	return tier{players: 16, mobs: 1399, statused: 260, marked: 130, contacts: 40, hits: 10}
}

// combatWorld is a populated shard running the combat example.
type combatWorld struct {
	tier    tier
	shard   *cardinal.Shard
	catalog *wire.Catalog
	lock    string
	owners  []cardinal.Identity
	names   []string
	players []cardinal.Entity
	mobs    []cardinal.Entity
	hitSpec combat.HookSpec
	hitKit  combat.AbilityKit
}

var combatWireOnce = sync.OnceValues(func() (*wire.Catalog, error) {
	shard, err := cardinal.NewShard(
		cardinal.ShardOptions{}, combat.Module(combat.Config{Physics: &arenaPhysics{}}), combat.ProjectileStub(),
	)
	if err != nil {
		return nil, err
	}

	lock, err := wire.ParseLock(combat.WireLock())
	if err != nil {
		return nil, err
	}

	return wire.Bind(shard.Schema(), lock, combat.WireCodecs()...)
})

func newCombatWorld(tb testing.TB, size tier) *combatWorld {
	tb.Helper()

	catalog, err := combatWireOnce()
	require.NoError(tb, err)

	shard, err := cardinal.NewShard(
		cardinal.ShardOptions{}, combat.Module(combat.Config{Physics: &arenaPhysics{}}), combat.ProjectileStub(),
	)
	require.NoError(tb, err)

	w := &combatWorld{
		tier: size, shard: shard, catalog: catalog, lock: combat.WireLock(),
		hitSpec: combat.HookSpec{Kind: combat.HookApplyDamage, Damage: 25, ModifierAmount: 10, Tag: "firebolt"},
		hitKit: combat.AbilityKit{
			AbilityID: "firebolt", Crit: combat.CritConfig{Chance: 0.25, Multiplier: 1.5},
		},
	}

	require.NoError(tb, cardinal.SetSingleton(shard, combat.DebugFlags{EnableDebugCommands: true}))

	w.spawnPlayers(tb)
	w.spawnMobs(tb)

	contacts := make([]combat.ContactPair, size.contacts)
	for i := range contacts {
		contacts[i] = combat.ContactPair{
			EntityA: w.players[i%size.players], EntityB: w.mobs[i],
			CategoryA: combat.CollisionCategoryPlayer, CategoryB: combat.CollisionCategoryEnemy,
		}
	}

	require.NoError(tb, cardinal.SetSingleton(shard, combat.ActiveContacts{Pairs: cardinal.ListOf(contacts...)}))

	return w
}

func (w *combatWorld) spawn(tb testing.TB, owner cardinal.Identity, components ...any) cardinal.Entity {
	tb.Helper()

	e, err := w.shard.Spawn(owner, components...)
	require.NoError(tb, err)

	return e
}

func (w *combatWorld) spawnChild(tb testing.TB, parent cardinal.Entity, components ...any) {
	tb.Helper()

	_, err := w.shard.SpawnChild(parent, components...)
	require.NoError(tb, err)
}

func (w *combatWorld) spawnPlayers(tb testing.TB) {
	tb.Helper()

	for i := range w.tier.players {
		name := fmt.Sprintf("player_%d", i)
		owner := cardinal.PlayerIdentity(name)

		p := w.spawn(tb, owner,
			combat.PlayerTag{Owner: owner, Nickname: name},
			combat.Health{HP: 1000000, MaxHP: 1000000, BaseMaxHP: 1000000},
			combat.Position{X: float64(i * 4), Y: 0},
			combat.Velocity{},
			combat.Metric{},
			combat.Stats{Power: 120, OffensivePotency: 110, SupportivePotency: 100, DamageDealtMultiplier: 1},
			combat.PlayerWildcards{DamageMultiplier: 1.15, ProjectileDamageMultiplier: 1.1, CritDamageBonus: 0.25},
		)

		w.owners = append(w.owners, owner)
		w.names = append(w.names, name)
		w.players = append(w.players, p)

		for slot := range 4 {
			w.spawnChild(tb, p,
				combat.AbilityInstance{
					Owner: p, Kit: combat.AbilityKit{AbilityID: fmt.Sprintf("ab_%d", slot)}, NumberOfCasts: 1,
				},
				combat.AbilityRuntime{
					OwnerEntity: p, IsAutoCast: slot < 3, Phase: combat.AbilityPhaseIdle,
					CooldownRemaining: 1000, CooldownStarted: true,
				},
			)
		}
	}
}

func (w *combatWorld) spawnMobs(tb testing.TB) {
	tb.Helper()

	const world cardinal.Identity = "world"

	for i := range w.tier.mobs {
		m := w.spawn(tb, world,
			combat.EnemyTag{Type: "fodder", IsElite: i%20 == 0},
			combat.EnemyStats{ContactDamage: 5, PierceValue: 1, BodyRadius: 0.5},
			combat.Health{HP: 1000000, MaxHP: 1000000},
			combat.Position{X: float64(i%20) * 1.5, Y: float64(i/20) * 1.5},
		)
		w.mobs = append(w.mobs, m)

		if i < w.tier.marked {
			w.markMob(tb, m)
		}

		if i < w.tier.statused {
			source := w.players[i%w.tier.players]

			w.spawnChild(tb, m, combat.DoT{
				Target: m, Source: source, DamagePerTick: 4, IsInfinite: true,
				TickInterval: 20, ElapsedTickInterval: uint32(i % 20), StatusKind: combat.StatusKindBurning,
				Tag: "burn",
			})
			w.spawnChild(tb, m, combat.Buff{
				Target: m, Source: source, BuffType: combat.BuffTypeMovementSpeed,
				ModifierAmount: -0.25, Infinite: true, Tag: "chill",
			})

			require.NoError(tb, cardinal.Set(w.shard, m, combat.BuffList{MovementSpeedModifierSum: -0.25}))
		}
	}

	w.spawn(tb, world,
		combat.EnemyTag{Type: "lava_wyrm", IsBoss: true},
		combat.BossMetadata{BossID: "lava_wyrm", DefenseMultiplier: 15, Featured: true},
		combat.Health{HP: 5000000, MaxHP: 5000000},
		combat.Position{X: 15, Y: 15},
	)
}

func (w *combatWorld) markMob(tb testing.TB, m cardinal.Entity) {
	tb.Helper()

	var st combat.StackState

	st.Apply(combat.StackApplication{
		Key: "sliced", Count: 3, DurationTicks: 1 << 30, SlowPerStep: 0.15, SlowStepSize: 3,
	}, 0)

	require.NoError(tb, cardinal.Set(w.shard, m, combat.Stunned{UntilTick: 1 << 30, EffectID: "stun"}))
	require.NoError(tb, cardinal.Set(w.shard, m, combat.RendMark{UntilTick: 1 << 30}))
	require.NoError(tb, cardinal.Set(w.shard, m, st))
}

// inputs appends one tick's inputs to buf: the ability hits that land, then a command per player.
func (w *combatWorld) inputs(buf []cardinal.Input, tick int) []cardinal.Input {
	for k := range w.tier.hits {
		buf = append(buf, cardinal.Input{Sender: cardinal.HostIdentity, Body: combat.ExecuteHookSignal{
			Context: combat.HookContext{
				Caster: w.players[k%w.tier.players], Target: w.mobs[(tick+k)%w.tier.mobs],
				AbilityID: w.hitKit.AbilityID, Kit: w.hitKit, HasKit: true, Spec: w.hitSpec,
				EntityType: combat.EntityTypeEnemy, SourceKind: combat.SourceKindProjectile,
			},
		}})
	}

	for i, owner := range w.owners {
		buf = append(buf, cardinal.Input{
			Sender: owner, Body: combat.AttackPlayerCommand{TargetNickname: w.names[i], Damage: 1},
		})
	}

	return buf
}

// script returns the inputs of a cycle of ticks, built before any timer starts.
func (w *combatWorld) script() [][]cardinal.Input {
	inputs := make([][]cardinal.Input, w.tier.mobs)
	for tick := range inputs {
		inputs[tick] = w.inputs(nil, tick)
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
